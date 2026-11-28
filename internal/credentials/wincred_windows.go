//go:build windows

package credentials

import (
	"errors"

	"github.com/danieljoos/wincred"
)

// Windows stores secrets as Credential Manager generic credentials
// (CRED_PERSIST_LOCAL_MACHINE: survives logoff, bound to this Windows user).
type Windows struct{}

func NewSystem() Store { return Windows{} }

func (Windows) Put(ref, user, secret string) error {
	c := wincred.NewGenericCredential(ref)
	c.UserName = user
	c.CredentialBlob = []byte(secret)
	c.Persist = wincred.PersistLocalMachine
	return c.Write()
}

func (Windows) Get(ref string) (string, string, error) {
	c, err := wincred.GetGenericCredential(ref)
	if err != nil {
		if errors.Is(err, wincred.ErrElementNotFound) {
			return "", "", ErrNotFound
		}
		return "", "", err
	}
	return c.UserName, string(c.CredentialBlob), nil
}

func (Windows) Delete(ref string) error {
	c, err := wincred.GetGenericCredential(ref)
	if err != nil {
		return nil
	}
	return c.Delete()
}
