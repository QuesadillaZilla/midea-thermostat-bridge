package main

import (
	"encoding/binary"
	"math"
)

// Control-frame construction. Pure (no syscalls) so it builds and is testable
// on any platform; the actual queue injection lives in control.go (linux/arm).
//
// Frame templates and message layout: jeffmcfadden/midea-thermostat
// (tools/thermostat_api.c), corroborated by on-device analysis.

const (
	eventMsmartFrame = 0x30000 // dev_app event: "msmart frame received"
	msgBufSize       = 1056    // mtext length passed to msgsnd
	longSize         = 4       // sizeof(long) on 32-bit ARM

	minTempF = 60
	maxTempF = 86
)

// 29-byte temperature frame. frame[23] := tempF*2+50. No checksum.
var tempFrameTemplate = []byte{
	0xaa, 0x1c, 0x44, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x02, 0x02, 0xd0, 0x02, 0x41, 0x00, 0x00, 0x00,
	0x01, 0x02, 0x03, 0x00, 0x00, 0x00, 0x01, 0xc6,
	0x00, 0x00, 0xc9, 0x5d, 0x96,
}

// 47-byte mode frame. heat: [35]=0x04,[41]=0x0b; cool: [35]=0x02,[41]=0x0a.
var modeFrameTemplate = []byte{
	0xaa, 0x2e, 0x44, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x02, 0x02, 0xd0, 0x05, 0x41, 0x00, 0x00, 0x00,
	0x01, 0x02, 0x67, 0x00, 0x00, 0x00, 0x01, 0x02,
	0x01, 0x00, 0x00, 0x00, 0x01, 0x03, 0x02, 0x00,
	0x00, 0x00, 0x01, 0x02, 0x1f, 0x00, 0x00, 0x00,
	0x01, 0x0a, 0x00, 0x00, 0xd9, 0x42, 0xb8,
}

func buildTempFrame(tempF int) ([]byte, error) {
	if tempF < minTempF || tempF > maxTempF {
		return nil, &rangeError{tempF}
	}
	f := append([]byte(nil), tempFrameTemplate...)
	f[23] = byte(tempF*2 + 50)
	return f, nil
}

func buildModeFrame(mode string) ([]byte, error) {
	f := append([]byte(nil), modeFrameTemplate...)
	switch mode {
	case "heat":
		f[35] = 0x04
		f[41] = 0x0b
	case "cool":
		f[35] = 0x02
		f[41] = 0x0a
	default:
		return nil, &modeError{mode}
	}
	return f, nil
}

// buildMessage lays a frame into the SysV message buffer:
// [ long mtype=1 ][ mtext: 0..3=0, 4..7=event, 8..11=frameSize, 12..=frame, rest=0 ]
func buildMessage(frame []byte) []byte {
	buf := make([]byte, longSize+msgBufSize)
	binary.LittleEndian.PutUint32(buf[0:], 1) // mtype = 1
	mtext := buf[longSize:]
	binary.LittleEndian.PutUint32(mtext[4:], eventMsmartFrame)
	binary.LittleEndian.PutUint32(mtext[8:], uint32(len(frame)))
	copy(mtext[12:], frame)
	return buf
}

// kvEntry is one key/value pair of a UI "event 0" control message. Captured on
// the unit: power off is the single entry 0=0; power on from the touchscreen is
// 0=1 (power), 3=4 (mode, heat), 25=0, 30=0, 1=<float32 setpoint>, 31=0.
type kvEntry struct{ key, val uint32 }

// buildPowerMessage builds the queue message the touchscreen sends for power
// off (on=false) or for power on into heat at setpointF (on=true, mode "heat").
// It returns nil for anything with no captured example: other modes, or a
// setpoint outside 60-86.
func buildPowerMessage(on bool, mode string, setpointF int) []byte {
	var entries []kvEntry
	if !on {
		entries = []kvEntry{{0, 0}}
	} else {
		if mode != "heat" || setpointF < minTempF || setpointF > maxTempF {
			return nil
		}
		entries = []kvEntry{
			{0, 1},
			{3, 4},
			{25, 0},
			{30, 0},
			{1, math.Float32bits(float32(setpointF))},
			{31, 0},
		}
	}
	buf := make([]byte, longSize+msgBufSize)
	binary.LittleEndian.PutUint32(buf[0:], 1) // mtype = 1
	mtext := buf[longSize:]                   // tag (0..3) and event (4..7) stay 0
	binary.BigEndian.PutUint16(mtext[8:], uint16(len(entries)))
	for i, e := range entries {
		o := 12 + 8*i
		binary.LittleEndian.PutUint32(mtext[o:], e.key)
		binary.LittleEndian.PutUint32(mtext[o+4:], e.val)
	}
	return buf
}

type rangeError struct{ t int }

func (e *rangeError) Error() string {
	return "temperature out of range 60-86: " + itoa(e.t)
}

type modeError struct{ m string }

func (e *modeError) Error() string {
	return "mode not supported for control (only heat/cool): " + e.m
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [12]byte
	p := len(b)
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		p--
		b[p] = '-'
	}
	return string(b[p:])
}
