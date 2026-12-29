//go:build !windows

package main

import "errors"

// showWindow only exists on Windows.
func showWindow(*session) error { return errors.New("the window needs Windows; use --text") }

func alert(string) {}
