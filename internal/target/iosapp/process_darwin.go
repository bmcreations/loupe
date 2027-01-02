package iosapp

import (
	"bytes"
	"os"

	"golang.org/x/sys/unix"
)

// processes lists this user's, but not those the system does not describe.
func processes() ([]process, error) {
	infos, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
	if err != nil {
		return nil, err
	}
	var all []process
	for i := range infos {
		if p, ok := describe(&infos[i]); ok {
			all = append(all, p)
		}
	}
	return all, nil
}

func processByID(pid int) (process, bool) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return process{}, false
	}
	return describe(info)
}

func describe(info *unix.KinfoProc) (process, bool) {
	p := process{pid: int(info.Proc.P_pid), parent: int(info.Eproc.Ppid), group: int(info.Eproc.Pgid), started: info.Proc.P_starttime.Nano()}
	// The number of arguments, then the program's path.
	args, err := unix.SysctlRaw("kern.procargs2", p.pid)
	if err != nil || len(args) < 4 {
		return p, false
	}
	program, _, _ := bytes.Cut(args[4:], []byte{0})
	p.program = string(program)
	return p, p.program != ""
}
