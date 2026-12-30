package ios

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

var simProcesses = func() ([]unix.KinfoProc, error) {
	return unix.SysctlKinfoProcSlice("kern.proc.uid", os.Getuid())
}

var simProcArgs = func(pid int32) ([]byte, error) {
	return unix.SysctlRaw("kern.procargs2", int(pid))
}

// simulatorJobs lists running jobs in launchctl's pid, status, label format.
// Callers only read pid and label. A partial list could make a running app
// look stopped, so leave any uncertain answer to launchctl.
func simulatorJobs(udid string) (string, bool) {
	ps, err := simProcesses()
	if err != nil {
		return "", false
	}
	const zombie = 5 // SZOMB in sys/proc.h: exited, awaiting collection.
	want := []byte("/Devices/" + udid + "/")
	var root int32
	for i := range ps {
		p := &ps[i].Proc
		if p.P_stat == zombie || unix.ByteSliceToString(p.P_comm[:]) != "launchd_sim" {
			continue
		}
		raw, err := simProcArgs(p.P_pid)
		argv, _, ok := splitProcArgs(raw)
		if err != nil || !ok {
			return "", false
		}
		if bytes.Contains(argv, want) {
			if root != 0 {
				return "", false
			}
			root = p.P_pid
		}
	}
	if root == 0 {
		return "", false
	}

	var list strings.Builder
	for i := range ps {
		p := &ps[i]
		// A debugger becomes the parent while attached. The kernel keeps
		// launchd_sim as the original parent in p_oppid.
		if p.Proc.P_stat == zombie || (p.Eproc.Ppid != root && p.Proc.P_oppid != root) {
			continue
		}
		raw, err := simProcArgs(p.Proc.P_pid)
		_, env, ok := splitProcArgs(raw)
		if err != nil || !ok {
			return "", false
		}
		name := serviceName(env)
		if name == "" {
			return "", false
		}
		fmt.Fprintf(&list, "%d\t0\t%s\n", p.Proc.P_pid, name)
	}
	return list.String(), true
}

// kern.procargs2 starts with argc, the executable path and NUL padding.
// Count even empty arguments so a service name in argv cannot pass for
// one in the environment. Never log the buffer: it can contain secrets.
func splitProcArgs(raw []byte) (argv, env []byte, ok bool) {
	if len(raw) < 4 {
		return nil, nil, false
	}
	argc := binary.NativeEndian.Uint32(raw)
	_, rest, found := bytes.Cut(raw[4:], []byte{0})
	if !found || argc == 0 {
		return nil, nil, false
	}
	argv = bytes.TrimLeft(rest, "\x00")
	env = argv
	for range argc {
		_, env, found = bytes.Cut(env, []byte{0})
		if !found {
			return nil, nil, false
		}
	}
	return argv[:len(argv)-len(env)], env, true
}

func serviceName(env []byte) string {
	var name []byte
	for len(env) > 0 {
		entry, rest, ok := bytes.Cut(env, []byte{0})
		if !ok {
			return ""
		}
		if value, found := bytes.CutPrefix(entry, []byte("XPC_SERVICE_NAME=")); found {
			if name != nil || len(value) == 0 || bytes.ContainsAny(value, " \t\r\n") {
				return ""
			}
			name = value
		}
		env = rest
	}
	return string(name)
}
