// Package id generates the external IDs used as primary keys:
// a prefix, a hyphen and 16 random
// base62 characters.
package id

import "crypto/rand"

const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// Length is the number of random characters after the prefix.
const Length = 16

// New returns prefix + "-" + 16 random base62 characters, for example
// New("ws") = "ws-3kTMd9a0QbX7LcPz".
func New(prefix string) string {
	out := make([]byte, 0, len(prefix)+1+Length)
	out = append(out, prefix...)
	out = append(out, '-')
	var buf [32]byte
	for len(out) < cap(out) {
		// crypto/rand.Read never returns an error (Go 1.24 and later).
		_, _ = rand.Read(buf[:])
		for _, b := range buf {
			// 248 = 4*62: rejecting larger bytes keeps every character
			// equally likely.
			if b < 248 && len(out) < cap(out) {
				out = append(out, alphabet[b%62])
			}
		}
	}
	return string(out)
}
