//go:build !darwin

package main

import "context"

func startCLIKeepAwake(context.Context) func() {
	return func() {}
}
