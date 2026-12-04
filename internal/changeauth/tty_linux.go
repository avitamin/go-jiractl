//go:build linux

package changeauth

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type ttyTerminal struct {
	file   *os.File
	fd     int
	reader *bufio.Reader
	stop   func() bool
}

func openTTY(ctx context.Context) (approvalTerminal, error) {
	// A nonblocking descriptor lets Go interrupt a read or write on /dev/tty
	// using the poller, without leaving a goroutine reading the next prompt.
	fd, err := unix.Open("/dev/tty", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "/dev/tty")
	if err := file.SetDeadline(time.Time{}); err != nil {
		file.Close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = file.SetDeadline(time.Now()) })
	return &ttyTerminal{file: file, fd: fd, reader: bufio.NewReader(file), stop: stop}, nil
}

func (t *ttyTerminal) Close() error {
	t.stop()
	return t.file.Close()
}

func (t *ttyTerminal) WriteString(value string) error {
	_, err := io.WriteString(t.file, value)
	return err
}

func (t *ttyTerminal) readLine() ([]byte, error) {
	var line []byte
	for {
		part, err := t.reader.ReadSlice('\n')
		line = append(line, part...)
		clear(part)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && !(errors.Is(err, io.EOF) && len(line) > 0) {
			clear(line)
			return nil, err
		}
		return bytes.TrimSuffix(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\r'}), nil
	}
}

func (t *ttyTerminal) ReadLine(prompt string) (string, error) {
	if err := t.WriteString(prompt); err != nil {
		return "", err
	}
	line, err := t.readLine()
	return string(line), err
}

func (t *ttyTerminal) ReadPassword(prompt string) (phrase []byte, err error) {
	original, err := unix.IoctlGetTermios(t.fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	mode := *original
	mode.Lflag &^= unix.ECHO | unix.ECHONL
	mode.Lflag |= unix.ICANON | unix.ISIG
	mode.Iflag |= unix.ICRNL
	if err := unix.IoctlSetTermios(t.fd, unix.TCSETS, &mode); err != nil {
		return nil, err
	}
	defer func() {
		// Discard an unfinished secret line before returning the terminal.
		restoreErr := unix.IoctlSetTermios(t.fd, unix.TCSETSF, original)
		_, newlineErr := t.file.WriteString("\n")
		if err == nil {
			err = errors.Join(restoreErr, newlineErr)
		}
		if err != nil {
			clear(phrase)
			phrase = nil
		}
	}()
	if err := t.WriteString(prompt); err != nil {
		return nil, err
	}
	return t.readLine()
}
