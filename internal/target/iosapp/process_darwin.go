package iosapp

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"syscall"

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
	p := process{pid: int(info.Proc.P_pid), parent: int(info.Eproc.Ppid), started: info.Proc.P_starttime.Nano()}
	// The number of arguments, then the program's path.
	args, err := unix.SysctlRaw("kern.procargs2", p.pid)
	if err != nil || len(args) < 4 {
		return p, false
	}
	program, _, _ := bytes.Cut(args[4:], []byte{0})
	p.program = string(program)
	return p, p.program != ""
}

// canAdd fails when this user cannot put anything in folder. It writes nothing.
func canAdd(folder *os.Root) error {
	f, err := folder.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Faccessat(int(f.Fd()), ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS); err != nil {
		return fmt.Errorf("%s cannot be written: %w", folder.Name(), err)
	}
	return nil
}

// systemLink reports whether only the system can have put link in folder, and
// only it can replace it.
func systemLink(folder *os.Root, link fs.FileInfo) bool {
	in, err := folder.Stat(".")
	if err != nil || in.Mode()&0o022 != 0 {
		return false
	}
	for _, info := range []fs.FileInfo{in, link} {
		if owner, ok := info.Sys().(*syscall.Stat_t); !ok || owner.Uid != 0 {
			return false
		}
	}
	return true
}
