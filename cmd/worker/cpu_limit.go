package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func readCPULimit(path string, cpus int) (float64, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return float64(cpus), nil
	}
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 2 {
		return 0, fmt.Errorf("%s: expected CPU quota and period", path)
	}
	period, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || period == 0 {
		return 0, fmt.Errorf("%s: invalid CPU period %q", path, fields[1])
	}
	if fields[0] == "max" {
		return float64(cpus), nil
	}
	quota, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || quota == 0 {
		return 0, fmt.Errorf("%s: invalid CPU quota %q", path, fields[0])
	}
	return min(float64(quota)/float64(period), float64(cpus)), nil
}
