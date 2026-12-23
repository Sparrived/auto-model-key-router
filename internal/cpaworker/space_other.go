//go:build !linux

package cpaworker

import "os"

func preflightDisk(dir string) error {
	f, e := os.CreateTemp(dir, ".preflight-*")
	if e != nil {
		return errFile
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, e = f.Write(make([]byte, 256<<10)); e != nil || f.Sync() != nil {
		return errFile
	}
	return nil
}
