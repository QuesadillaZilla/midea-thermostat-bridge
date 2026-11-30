package main

import (
	"encoding/binary"
	"testing"
)

func TestTempFrameEncoding(t *testing.T) {
	// 72°F -> 72*2+50 = 194 = 0xC2 at index 23 (matches reference capture).
	f, err := buildTempFrame(72)
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != 29 {
		t.Fatalf("temp frame len = %d, want 29", len(f))
	}
	if f[23] != 0xC2 {
		t.Errorf("f[23] = 0x%02x, want 0xC2 for 72°F", f[23])
	}
	if f[0] != 0xAA || f[2] != 0x44 {
		t.Errorf("header = 0x%02x..0x%02x, want 0xAA/0x44", f[0], f[2])
	}
	// Trailing bytes must be preserved.
	if f[26] != 0xC9 || f[27] != 0x5D || f[28] != 0x96 {
		t.Errorf("trailing = % x, want c9 5d 96", f[26:])
	}
	// 68°F -> 0xBA (the current observed heat setpoint).
	f68, _ := buildTempFrame(68)
	if f68[23] != 0xBA {
		t.Errorf("f[23] = 0x%02x, want 0xBA for 68°F", f68[23])
	}
}

func TestTempFrameRange(t *testing.T) {
	for _, bad := range []int{59, 87, 0, 100} {
		if _, err := buildTempFrame(bad); err == nil {
			t.Errorf("buildTempFrame(%d) should fail (range 60-86)", bad)
		}
	}
	for _, ok := range []int{60, 72, 86} {
		if _, err := buildTempFrame(ok); err != nil {
			t.Errorf("buildTempFrame(%d) unexpected error: %v", ok, err)
		}
	}
}

func TestModeFrameEncoding(t *testing.T) {
	heat, err := buildModeFrame("heat")
	if err != nil {
		t.Fatal(err)
	}
	if len(heat) != 47 {
		t.Fatalf("mode frame len = %d, want 47", len(heat))
	}
	if heat[35] != 0x04 || heat[41] != 0x0b {
		t.Errorf("heat bytes = 0x%02x/0x%02x, want 0x04/0x0b", heat[35], heat[41])
	}
	cool, _ := buildModeFrame("cool")
	if cool[35] != 0x02 || cool[41] != 0x0a {
		t.Errorf("cool bytes = 0x%02x/0x%02x, want 0x02/0x0a", cool[35], cool[41])
	}
	if _, err := buildModeFrame("off"); err == nil {
		t.Error("buildModeFrame(off) should fail (no captured frame)")
	}
	if _, err := buildModeFrame("auto"); err == nil {
		t.Error("buildModeFrame(auto) should fail (no captured frame)")
	}
}

func TestMessageLayout(t *testing.T) {
	frame, _ := buildTempFrame(72)
	buf := buildMessage(frame)
	if len(buf) != longSize+msgBufSize {
		t.Fatalf("buf len = %d, want %d", len(buf), longSize+msgBufSize)
	}
	// mtype = 1
	if got := binary.LittleEndian.Uint32(buf[0:]); got != 1 {
		t.Errorf("mtype = %d, want 1", got)
	}
	mtext := buf[longSize:]
	if got := binary.LittleEndian.Uint32(mtext[0:]); got != 0 {
		t.Errorf("mtext[0:4] = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint32(mtext[4:]); got != eventMsmartFrame {
		t.Errorf("event = 0x%x, want 0x%x", got, eventMsmartFrame)
	}
	if got := binary.LittleEndian.Uint32(mtext[8:]); got != uint32(len(frame)) {
		t.Errorf("framesize = %d, want %d", got, len(frame))
	}
	for i, b := range frame {
		if mtext[12+i] != b {
			t.Fatalf("frame byte %d mismatch: 0x%02x vs 0x%02x", i, mtext[12+i], b)
		}
	}
}
