//go:build !windows

package check

import (
	"context"
	"errors"
	"net"
	"os/exec"

	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

var errWindowsOnly = errors.New("only available on Windows")

// Collect reads the facts of this PC.
func Collect(a dante.Adapter) Facts {
	return Facts{Address: From(readAddress(a))}
}

func readDrops(net.Interface) (Drops, error) { return Drops{}, errWindowsOnly }

func coreTimes() ([]coreTime, error) { return nil, errWindowsOnly }

func raisePriority(bool) error { return nil }

func pin(int) {}

func runProgram(ctx context.Context) error { return exec.CommandContext(ctx, "true").Run() }
