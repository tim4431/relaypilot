package main

import (
	"io"
	"log"
	"os"
	"syscall"
)

// The image normally runs as 10001. Only the bind-mount template starts
// the entrypoint as root, since Docker creates missing host folders as root.
func init() {
	if len(os.Args) < 2 || os.Args[1] != "--init-data" {
		return
	}
	os.Args = append(os.Args[:1], os.Args[2:]...)
	if os.Geteuid() != 0 {
		return
	}
	if err := dropContainerPrivileges(); err != nil {
		log.Fatalf("container initialization failed: %v", err)
	}
}

func dropContainerPrivileges() error {
	uid, gid := 10001, 10001
	standard := len(os.Args) >= 3 && os.Args[1] == "--container" && os.Args[2] == "--dir=/data"
	if standard {
		var err error
		uid, gid, err = dataOwner("/data")
		if err != nil {
			return err
		}
	}
	if err := syscall.Setgroups(nil); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	if err := syscall.Setuid(uid); err != nil {
		return err
	}
	// Re-exec as the selected user, retaining PID 1 and normal signal handling.
	return syscall.Exec("/proc/self/exe", os.Args, os.Environ())
}

func dataOwner(path string) (int, int, error) {
	d, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, 0, err
	}
	defer d.Close()
	info, err := d.Stat()
	if err != nil {
		return 0, 0, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Uid != 0 {
		gid := int(stat.Gid)
		if gid == 0 {
			gid = 10001
		}
		return int(stat.Uid), gid, nil
	}
	// Never recursively change a host folder. Even a hidden file makes
	// the directory ineligible for initialization.
	if _, err := d.Readdirnames(1); err != io.EOF {
		return 10001, 10001, err
	}
	if err := d.Chmod(0700); err != nil {
		return 0, 0, err
	}
	return 10001, 10001, d.Chown(10001, 10001)
}
