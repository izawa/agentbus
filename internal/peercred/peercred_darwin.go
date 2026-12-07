package peercred

import "golang.org/x/sys/unix"

func get(fd int) (Cred, error) {
	cred := Cred{UID: -1, PID: -1}
	x, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return cred, err
	}
	cred.UID = int(x.Uid)
	if pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID); err == nil {
		cred.PID = pid
	}
	return cred, nil
}
