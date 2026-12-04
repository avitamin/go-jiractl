//go:build !linux

package changeauth

import (
	"context"
	"errors"
)

func openTTY(context.Context) (approvalTerminal, error) {
	return nil, errors.New("write approval is supported only on Linux/WSL")
}

func (osSecureLoader) ReadRootFile(string) ([]byte, error) {
	return nil, errors.New("write policy is supported only on Linux/WSL")
}

func readPrivateKey(string) ([]byte, error) {
	return nil, errors.New("write approval is supported only on Linux/WSL")
}
