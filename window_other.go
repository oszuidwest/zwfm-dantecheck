//go:build !windows

package main

import (
	"context"
	"fmt"
	"os"
)

// showWindow only exists on Windows. Here it prints the address, for development.
func showWindow(ctx context.Context, url string, _ func()) error {
	fmt.Fprintln(os.Stderr, url)
	<-ctx.Done()
	return nil
}

func alert(string) {}
