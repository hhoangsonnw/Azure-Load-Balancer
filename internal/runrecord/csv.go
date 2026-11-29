package runrecord

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"
)

var header = []string{
	"run_id", "utc_start", "location", "scenario", "seed", "policy", "ingress", "cpu_limits",
	"offered_rps", "attempts", "successes", "dropped", "p50_ms", "p95_ms", "p99_ms",
	"cpu_sd", "fallback_rate", "credits_min", "detection_s", "repair_s", "cost_usd",
	"run_valid", "invalid_reason", "git_commit", "config_hash",
}

var ErrDuplicate = errors.New("run_id already exists")

func Check(path, id string) error {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH); err != nil {
		return err
	}
	return checkCSV(file, id)
}

func checkCSV(file io.Reader, id string) error {
	reader := csv.NewReader(file)
	got, err := reader.Read()
	if err != nil || !slices.Equal(got, header) {
		return errors.New("invalid runs.csv header")
	}
	for {
		row, err := reader.Read()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if row[0] == id {
			return fmt.Errorf("%w: %s", ErrDuplicate, id)
		}
	}
}

func Append(path string, row []string) error {
	if len(row) != len(header) || slices.Contains(row, "") {
		return errors.New("run record has missing fields")
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o644)
	created := err == nil
	if errors.Is(err, os.ErrExist) {
		file, err = os.OpenFile(path, os.O_RDWR|os.O_APPEND, 0)
	}
	if err != nil {
		return err
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	var data bytes.Buffer
	writer := csv.NewWriter(&data)
	if created && info.Size() == 0 {
		if err := writer.Write(header); err != nil {
			return err
		}
	} else {
		if err := checkCSV(file, row[0]); err != nil {
			return err
		}
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			data.WriteByte('\n')
		}
	}
	if err := writer.Write(row); err != nil {
		return err
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return err
	}
	if _, err := file.Write(data.Bytes()); err != nil {
		return errors.Join(err, file.Truncate(info.Size()))
	}
	return nil
}
