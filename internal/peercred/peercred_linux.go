package peercred

import "golang.org/x/sys/unix"

func get(fd int) (Cred, error) {
	u, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return Cred{UID: -1, PID: -1}, err
	}
	return Cred{UID: int(u.Uid), PID: int(u.Pid)}, nil
}
