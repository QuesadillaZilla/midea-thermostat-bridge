//go:build linux

// qpeek shows what is waiting in a System V message queue and puts every
// message back, in order, so the reader (dev_app) still gets it. It exists to
// capture the exact bytes a touchscreen press produces: pause dev_app, press,
// run qpeek, resume dev_app. It never invents messages; it only re-sends what
// it read.
//
//	qpeek -list           print the queues from /proc/sysvipc/msg
//	qpeek -id N           show and restore queue N (by msqid)
//	qpeek -id N -keep=false   show and consume (do not restore)
package main

import (
	"flag"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	sysMsgsnd = 301 // ARM EABI
	sysMsgrcv = 302
	ipcNowait = 04000
	maxText   = 8192
)

type msg struct {
	mtype int32
	text  []byte
}

func rcv(id int) (*msg, error) {
	buf := make([]byte, 4+maxText)
	n, _, e := syscall.Syscall6(sysMsgrcv, uintptr(id), uintptr(unsafe.Pointer(&buf[0])), maxText, 0, ipcNowait, 0)
	if e != 0 {
		return nil, e
	}
	t := *(*int32)(unsafe.Pointer(&buf[0]))
	return &msg{mtype: t, text: append([]byte(nil), buf[4:4+int(n)]...)}, nil
}

func snd(id int, m *msg) error {
	buf := make([]byte, 4+len(m.text))
	*(*int32)(unsafe.Pointer(&buf[0])) = m.mtype
	copy(buf[4:], m.text)
	_, _, e := syscall.Syscall6(sysMsgsnd, uintptr(id), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(m.text)), ipcNowait, 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

func main() {
	list := flag.Bool("list", false, "list queues")
	id := flag.Int("id", -1, "queue msqid")
	keep := flag.Bool("keep", true, "put messages back after reading")
	flag.Parse()

	if *list {
		b, err := os.ReadFile("/proc/sysvipc/msg")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Stdout.Write(b)
		return
	}
	if *id < 0 {
		fmt.Fprintln(os.Stderr, "need -id N or -list")
		os.Exit(2)
	}

	var got []*msg
	for {
		m, err := rcv(*id)
		if err != nil {
			if err != syscall.ENOMSG {
				fmt.Fprintf(os.Stderr, "msgrcv: %v\n", err)
			}
			break
		}
		got = append(got, m)
	}
	fmt.Printf("queue %d: %d message(s)\n", *id, len(got))
	for i, m := range got {
		fmt.Printf("msg %d: mtype=%d len=%d\n", i, m.mtype, len(m.text))
		for o := 0; o < len(m.text); o += 16 {
			e := o + 16
			if e > len(m.text) {
				e = len(m.text)
			}
			fmt.Printf("  %04x:", o)
			for _, c := range m.text[o:e] {
				fmt.Printf(" %02x", c)
			}
			fmt.Println()
		}
	}
	if *keep {
		for i, m := range got {
			if err := snd(*id, m); err != nil {
				fmt.Fprintf(os.Stderr, "RESTORE FAILED for msg %d: %v\n", i, err)
				os.Exit(1)
			}
		}
		fmt.Printf("restored %d message(s)\n", len(got))
	}
}
