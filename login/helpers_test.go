package login

import (
	"crypto/sha1" //nolint:gosec // mysql_native_password is defined with SHA-1

	"github.com/jlrickert/siphon/engine"
)

func sha1Sum(b []byte) []byte {
	s := sha1.Sum(b) //nolint:gosec
	return s[:]
}

func engineKind(k string) engine.Kind { return engine.Kind(k) }
