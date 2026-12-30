package cloud

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// openPTY returns a new pseudo-terminal pair.
func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	var name [128]byte
	if err = ioctl(master, syscall.TIOCPTYGRANT, nil); err == nil {
		if err = ioctl(master, syscall.TIOCPTYUNLK, nil); err == nil {
			err = ioctl(master, syscall.TIOCPTYGNAME, unsafe.Pointer(&name[0]))
		}
	}
	if err == nil {
		path, _, _ := bytes.Cut(name[:], []byte{0})
		slave, err = os.OpenFile(string(path), os.O_RDWR|syscall.O_NOCTTY, 0)
	}
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}
