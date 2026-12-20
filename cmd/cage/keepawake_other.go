//go:build !darwin

package main

import "context"

func startCLIKeepAwake(context.Context, string) func() {
	return func() {}
}
