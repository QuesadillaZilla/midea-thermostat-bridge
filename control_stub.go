//go:build !(linux && arm)

package main

import "fmt"

// Host/dev stub: the SysV message-queue control path only exists on the
// linux/arm device. This lets the package build and be tested natively; the
// frame-building logic (frames.go) is shared and fully exercised by tests.
type Controller struct {
	QueuePath string
	ProjID    int
	DryRun    bool
}

func (c *Controller) SendTemperature(tempF int) error {
	if _, err := buildTempFrame(tempF); err != nil {
		return err
	}
	return fmt.Errorf("control path only runs on the linux/arm device")
}

func (c *Controller) SendMode(mode string) error {
	if _, err := buildModeFrame(mode); err != nil {
		return err
	}
	return fmt.Errorf("control path only runs on the linux/arm device")
}

func (c *Controller) SendPower(on bool, mode string, setpointF int) error {
	if buildPowerMessage(on, mode, setpointF) == nil {
		return fmt.Errorf("no captured power message for on=%v mode=%q setpoint=%d", on, mode, setpointF)
	}
	return fmt.Errorf("control path only runs on the linux/arm device")
}
