package secretstore

import (
	"errors"
	"testing"

	"github.com/zalando/go-keyring"
	"pgregory.net/rapid"
)

var _ Backend = OSBackend{}

type secretKey struct {
	service string
	user    string
}

type secretStoreSM struct {
	sut   Backend
	model map[secretKey]string
	svcs  []string
	users []string
}

func newSecretStoreSM() *secretStoreSM {
	keyring.MockInit()
	return &secretStoreSM{
		sut:   OSBackend{},
		model: make(map[secretKey]string),
		// Deliberately include overlapping prefix/suffix pairs ("a"+"bc" vs "ab"+"c")
		// to ensure service/user pairs remain strictly isolated.
		svcs:  []string{"thimble", "a", "ab", "svc/with:sep"},
		users: []string{"alice", "bc", "c", "did:plc:xyz"},
	}
}

func (sm *secretStoreSM) Set(t *rapid.T) {
	svc := rapid.SampledFrom(sm.svcs).Draw(t, "service")
	usr := rapid.SampledFrom(sm.users).Draw(t, "user")
	val := rapid.StringN(0, 64, -1).Draw(t, "value")

	if err := sm.sut.Set(svc, usr, val); err != nil {
		t.Fatalf("Set(%q, %q) failed: %v", svc, usr, err)
	}
	sm.model[secretKey{svc, usr}] = val
}

func (sm *secretStoreSM) Get(t *rapid.T) {
	svc := rapid.SampledFrom(sm.svcs).Draw(t, "service")
	usr := rapid.SampledFrom(sm.users).Draw(t, "user")

	got, err := sm.sut.Get(svc, usr)
	want, exists := sm.model[secretKey{svc, usr}]
	if !exists {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("Get(%q, %q) missing err = %v, want ErrNotFound", svc, usr, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Get(%q, %q) failed: %v", svc, usr, err)
	}
	if got != want {
		t.Fatalf("Get(%q, %q) = %q, want %q", svc, usr, got, want)
	}
}

func (sm *secretStoreSM) Delete(t *rapid.T) {
	svc := rapid.SampledFrom(sm.svcs).Draw(t, "service")
	usr := rapid.SampledFrom(sm.users).Draw(t, "user")

	err := sm.sut.Delete(svc, usr)
	k := secretKey{svc, usr}
	if _, exists := sm.model[k]; !exists {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("Delete(%q, %q) missing err = %v, want ErrNotFound", svc, usr, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Delete(%q, %q) failed: %v", svc, usr, err)
	}
	delete(sm.model, k)
}

func (sm *secretStoreSM) Check(t *rapid.T) {
	for _, svc := range sm.svcs {
		for _, usr := range sm.users {
			got, err := sm.sut.Get(svc, usr)
			want, exists := sm.model[secretKey{svc, usr}]
			if exists {
				if err != nil || got != want {
					t.Fatalf("Check Get(%q, %q) = (%q, %v), want (%q, nil)", svc, usr, got, err, want)
				}
			} else if !errors.Is(err, ErrNotFound) {
				t.Fatalf("Check Get(%q, %q) missing err = %v, want ErrNotFound", svc, usr, err)
			}
		}
	}
}

func TestPropOSBackend_StateMachine(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		sm := newSecretStoreSM()
		t.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestPropOSBackend_ErrorPropagation(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		sentinel := errors.New(rapid.StringN(1, 32, -1).Draw(t, "err_msg"))
		keyring.MockInitWithError(sentinel)
		defer keyring.MockInit()

		svc := rapid.StringN(1, 16, -1).Draw(t, "service")
		usr := rapid.StringN(1, 16, -1).Draw(t, "user")
		val := rapid.StringN(0, 32, -1).Draw(t, "value")

		var b OSBackend
		if err := b.Set(svc, usr, val); !errors.Is(err, sentinel) {
			t.Fatalf("Set err = %v, want %v", err, sentinel)
		}
		if _, err := b.Get(svc, usr); !errors.Is(err, sentinel) {
			t.Fatalf("Get err = %v, want %v", err, sentinel)
		}
		if err := b.Delete(svc, usr); !errors.Is(err, sentinel) {
			t.Fatalf("Delete err = %v, want %v", err, sentinel)
		}
	})
}

func TestPropOSBackend_RawKeyringInterop(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		keyring.MockInit()
		svc := rapid.StringN(1, 24, -1).Draw(t, "service")
		usr := rapid.StringN(1, 24, -1).Filter(func(s string) bool { return s != svc }).Draw(t, "user")
		val1 := rapid.StringN(0, 64, -1).Draw(t, "val1")
		val2 := rapid.StringN(0, 64, -1).Draw(t, "val2")

		var b OSBackend

		// Raw keyring -> OSBackend
		if err := keyring.Set(svc, usr, val1); err != nil {
			t.Fatalf("raw keyring.Set(%q, %q): %v", svc, usr, err)
		}
		got, err := b.Get(svc, usr)
		if err != nil || got != val1 {
			t.Fatalf("OSBackend.Get(%q, %q) = (%q, %v), want (%q, nil)", svc, usr, got, err, val1)
		}
		if _, err := b.Get(usr, svc); !errors.Is(err, ErrNotFound) {
			t.Fatalf("OSBackend.Get(swapped %q, %q) err = %v, want ErrNotFound", usr, svc, err)
		}
		if err := b.Delete(svc, usr); err != nil {
			t.Fatalf("OSBackend.Delete(%q, %q): %v", svc, usr, err)
		}
		if _, err := keyring.Get(svc, usr); !errors.Is(err, keyring.ErrNotFound) {
			t.Fatalf("raw keyring.Get after OSBackend.Delete err = %v, want ErrNotFound", err)
		}

		// OSBackend -> raw keyring
		if err := b.Set(svc, usr, val2); err != nil {
			t.Fatalf("OSBackend.Set(%q, %q): %v", svc, usr, err)
		}
		got, err = keyring.Get(svc, usr)
		if err != nil || got != val2 {
			t.Fatalf("raw keyring.Get(%q, %q) = (%q, %v), want (%q, nil)", svc, usr, got, err, val2)
		}
		if _, err := keyring.Get(usr, svc); !errors.Is(err, keyring.ErrNotFound) {
			t.Fatalf("raw keyring.Get(swapped %q, %q) err = %v, want ErrNotFound", usr, svc, err)
		}
		if err := keyring.Delete(svc, usr); err != nil {
			t.Fatalf("raw keyring.Delete(%q, %q): %v", svc, usr, err)
		}
		if _, err := b.Get(svc, usr); !errors.Is(err, ErrNotFound) {
			t.Fatalf("OSBackend.Get after raw keyring.Delete err = %v, want ErrNotFound", err)
		}
	})
}
