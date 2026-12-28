// Dantecheck checks whether a Windows PC is ready for Dante. It changes nothing.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/oszuidwest/zwfm-dantecheck/internal/check"
	"github.com/oszuidwest/zwfm-dantecheck/internal/dante"
)

// Version is set at build time.
var Version = "dev"

// listenTime is long enough to hear a few messages from every device.
const listenTime = 15 * time.Second

func main() {
	// On Windows, SIGTERM arrives when someone closes the console.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := command(ctx, os.Args[1:], os.Stdout)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func command(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("dantecheck", flag.ContinueOnError)
	name := fs.String("adapter", "Dante", "name of the network adapter used for Dante")
	duration := fs.Duration("duration", listenTime, "how long to listen to the Dante network")
	text := fs.Bool("text", false, "print the results here instead of in a window")
	load := fs.Bool("stress", false, "with --text: run the stress test after the check; about 6 minutes of heavy load, never while on air or recording")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unknown argument %q", fs.Arg(0))
	}
	o := options{groups: dante.StandardGroups(), duration: *duration, pause: 5 * time.Second, reports: reportsDir()}
	if *load || !*text { // in the window, the stress test only starts after a click
		o.phases = check.Phases()
	}
	if !*text {
		err := serve(ctx, o, *name)
		if err != nil {
			alert("dantecheck cannot start: " + err.Error())
		}
		return err
	}
	all, err := adapters()
	if err != nil {
		return err
	}
	if o.adapter, err = pick(all, *name); err != nil {
		return fmt.Errorf("%w; choose one with --adapter", err)
	}
	return report(ctx, out, o)
}

// reportsDir is outside the folders of a user, because dantecheck often runs as administrator.
func reportsDir() string {
	return filepath.Join(cmp.Or(os.Getenv("ProgramData"), os.TempDir()), "dantecheck")
}

var errNoAdapter = errors.New("network adapter not found")

func adapters() ([]dante.Adapter, error) {
	all, err := dante.Adapters()
	if err == nil && len(all) == 0 {
		err = errors.New("no active network adapter with an IPv4 address found. Check the cable, then start dantecheck again")
	}
	return all, err
}

// pick finds an adapter by name. Windows ignores the case, so this does too.
func pick(all []dante.Adapter, name string) (dante.Adapter, error) {
	names := make([]string, 0, len(all))
	for _, a := range all {
		if strings.EqualFold(a.Name, name) {
			return a, nil
		}
		names = append(names, a.Name)
	}
	return dante.Adapter{}, fmt.Errorf("%w: %q (available: %s)", errNoAdapter, name, strings.Join(names, ", "))
}

// report prints the results as text.
func report(ctx context.Context, out io.Writer, o options) error {
	fmt.Fprintf(out, "dantecheck %s, %s, adapter %s. Listening for %s.\n\n", Version, time.Now().Format(time.DateTime), o.adapter.Name, check.Duration(o.duration))
	var last examination
	err := examine(ctx, o, begin(o), func(e examination) {
		if e.Listened && !last.Listened {
			check.Write(out, e.Results)
			if len(e.Events) > 0 {
				check.WriteWatch(out, e.Events, e.Flows)
			}
			if len(o.phases) > 0 && ctx.Err() == nil {
				fmt.Fprint(out, "\nStress test. Press Ctrl+C to stop.\n\n")
			}
		}
		check.Write(out, e.Tested[len(last.Tested):])
		last = e
	})
	if err != nil {
		return err
	}
	if last.Stopped {
		fmt.Fprintln(out, "\nStopped. These are the results so far.")
	}
	_, err = fmt.Fprintf(out, "\nResult: %s\n", check.Worst(last.all()))
	return err
}
