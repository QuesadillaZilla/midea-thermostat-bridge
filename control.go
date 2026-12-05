//go:build linux && arm

package main

import (
	"fmt"
	"log"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	ipcNoWait = 0x800 // IPC_NOWAIT

	// Multiplexed ipc() fallback, used only if the direct msg* syscalls
	// return ENOSYS on this kernel.
	sysIPC    = 117
	ipcMsgsnd = 11
	ipcMsgget = 13
)

// Controller injects control frames into the dev_app SysV message queue.
type Controller struct {
	QueuePath string
	ProjID    int
	DryRun    bool
}

func (c *Controller) SendTemperature(tempF int) error {
	frame, err := buildTempFrame(tempF)
	if err != nil {
		return err
	}
	return c.send(frame)
}

func (c *Controller) SendMode(mode string) error {
	frame, err := buildModeFrame(mode)
	if err != nil {
		return err
	}
	return c.send(frame)
}

// SendPower sends the touchscreen's power message: off, or on into heat at setpointF.
func (c *Controller) SendPower(on bool, mode string, setpointF int) error {
	buf := buildPowerMessage(on, mode, setpointF)
	if buf == nil {
		return fmt.Errorf("no captured power message for on=%v mode=%q setpoint=%d", on, mode, setpointF)
	}
	if c.DryRun {
		log.Printf("[dry-run] would inject power message on=%v mode=%q setpoint=%d", on, mode, setpointF)
		return nil
	}
	return c.inject(buf, fmt.Sprintf("power message on=%v", on))
}

func (c *Controller) send(frame []byte) error {
	if c.DryRun {
		log.Printf("[dry-run] would inject %d-byte frame: % x", len(frame), frame)
		return nil
	}
	return c.inject(buildMessage(frame), fmt.Sprintf("%d-byte frame", len(frame)))
}

func (c *Controller) inject(buf []byte, what string) error {
	key, err := ftok(c.QueuePath, c.ProjID)
	if err != nil {
		return fmt.Errorf("ftok(%s): %w", c.QueuePath, err)
	}
	qid, err := msgget(key, 0o666)
	if err != nil {
		return fmt.Errorf("msgget: %w", err)
	}
	if err := msgsnd(qid, buf, msgBufSize, ipcNoWait); err != nil {
		return fmt.Errorf("msgsnd: %w", err)
	}
	log.Printf("injected %s into queue %d", what, qid)
	return nil
}

// ftok reproduces glibc's key derivation from a file's device+inode and proj id.
func ftok(path string, projID int) (int, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	key := (int(st.Ino) & 0xffff) | ((int(st.Dev) & 0xff) << 16) | ((projID & 0xff) << 24)
	return key, nil
}

func msgget(key, flag int) (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_MSGGET, uintptr(key), uintptr(flag), 0)
	if errno == unix.ENOSYS {
		r, _, errno = unix.Syscall6(sysIPC, ipcMsgget, uintptr(key), uintptr(flag), 0, 0, 0)
	}
	if errno != 0 {
		return 0, errno
	}
	return int(r), nil
}

func msgsnd(qid int, buf []byte, msgsz, flag int) error {
	_, _, errno := unix.Syscall6(unix.SYS_MSGSND,
		uintptr(qid), uintptr(unsafe.Pointer(&buf[0])), uintptr(msgsz), uintptr(flag), 0, 0)
	if errno == unix.ENOSYS {
		// ipc(MSGSND, qid, msgsz, flag, ptr): the buffer pointer is the 5th arg.
		_, _, errno = unix.Syscall6(sysIPC, ipcMsgsnd,
			uintptr(qid), uintptr(msgsz), uintptr(flag), uintptr(unsafe.Pointer(&buf[0])), 0)
	}
	runtime.KeepAlive(buf)
	if errno != 0 {
		return errno
	}
	return nil
}
