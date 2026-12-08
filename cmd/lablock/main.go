package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/hhoangsonnw/Azure-Load-Balancer/internal/lablock"
)

func run(args []string) error {
	if len(args) == 1 && args[0] == "verify" {
		path, err := lablock.Path()
		if err != nil {
			return err
		}
		return lablock.Verify(path)
	}
	if len(args) < 4 || args[0] != "exec" || args[1] == "" || args[2] != "--" {
		return errors.New("usage: lablock verify | lablock exec <kind> -- <command> [args...]")
	}
	checkout := os.Getenv("CLOUDADAPT_LAB_LOCK_CHECKOUT")
	if checkout == "" {
		var err error
		checkout, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	path, err := lablock.Path()
	if err != nil {
		return err
	}
	// A script uses this PID to recognize its own re-exec. Its children
	// still have to prove ownership through the kernel lock.
	if err := os.Setenv("CLOUDADAPT_LAB_LOCK_PID", strconv.Itoa(os.Getpid())); err != nil {
		return err
	}
	return lablock.Exec(path, lablock.Info{
		Kind: args[1], PID: os.Getpid(), Checkout: checkout, Started: time.Now().UTC(),
	}, args[3:])
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
