package secretstore

import "github.com/zalando/go-keyring"

// ErrNotFound is returned when a secret entry does not exist in the backend.
var ErrNotFound = keyring.ErrNotFound

// Backend abstracts OS keyring storage so auth stores can share one adapter
// and swap in in-memory implementations for tests.
type Backend interface {
	Get(service, user string) (string, error)
	Set(service, user, value string) error
	Delete(service, user string) error
}

// OSBackend delegates to the system keyring via zalando/go-keyring.
type OSBackend struct{}

func (OSBackend) Get(service, user string) (string, error) {
	return keyring.Get(service, user)
}

func (OSBackend) Set(service, user, value string) error {
	return keyring.Set(service, user, value)
}

func (OSBackend) Delete(service, user string) error {
	return keyring.Delete(service, user)
}
