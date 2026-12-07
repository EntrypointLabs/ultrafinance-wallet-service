// A small Borsh writer and reader for the few shapes Squads arguments and accounts use.
// Integers are little-endian, a vec or bytes is a u32 length then the items, and an option is one byte then the value.
// The reader records the first short read and returns zero values after it, so callers check err once at the end.

package squads

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"

	sol "github.com/gagliardetto/solana-go"
)

var ErrShortData = errors.New("squads: account data is too short")

// writer builds Borsh-encoded bytes.
type writer struct {
	buf []byte
}

// u8 writes one byte.
func (w *writer) u8(v uint8) { w.buf = append(w.buf, v) }

// u16 writes a 16-bit number.
func (w *writer) u16(v uint16) { w.buf = binary.LittleEndian.AppendUint16(w.buf, v) }

// u32 writes a 32-bit number.
func (w *writer) u32(v uint32) { w.buf = binary.LittleEndian.AppendUint32(w.buf, v) }

// u64 writes a 64-bit number.
func (w *writer) u64(v uint64) { w.buf = binary.LittleEndian.AppendUint64(w.buf, v) }

// boolean writes true as 1 and false as 0.
func (w *writer) boolean(v bool) {
	if v {
		w.u8(1)
		return
	}
	w.u8(0)
}

// key writes a 32-byte public key.
func (w *writer) key(k sol.PublicKey) { w.buf = append(w.buf, k.Bytes()...) }

// bytes writes a length-prefixed byte string.
func (w *writer) bytes(b []byte) {
	w.u32(uint32(len(b)))
	w.buf = append(w.buf, b...)
}

// optKey writes an optional public key.
func (w *writer) optKey(k *sol.PublicKey) {
	if k == nil {
		w.u8(0)
		return
	}
	w.u8(1)
	w.key(*k)
}

// optString writes an optional string; an empty string is written as none.
func (w *writer) optString(s string) {
	if s == "" {
		w.u8(0)
		return
	}
	w.u8(1)
	w.bytes([]byte(s))
}

// keys writes a vec of public keys.
func (w *writer) keys(ks []sol.PublicKey) {
	w.u32(uint32(len(ks)))
	for _, k := range ks {
		w.key(k)
	}
}

// reader walks Borsh-encoded bytes and remembers the first short read.
type reader struct {
	buf []byte
	err error
}

// take returns the next n bytes, or nil once the data has run out.
func (r *reader) take(n int) []byte {
	if r.err != nil || len(r.buf) < n {
		r.err = ErrShortData
		return nil
	}
	out := r.buf[:n]
	r.buf = r.buf[n:]
	return out
}

// u8 reads one byte.
func (r *reader) u8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

// u16 reads a 16-bit number.
func (r *reader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

// u32 reads a 32-bit number.
func (r *reader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

// u64 reads a 64-bit number.
func (r *reader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

// key reads a 32-byte public key.
func (r *reader) key() sol.PublicKey {
	if b := r.take(32); b != nil {
		return sol.PublicKeyFromBytes(b)
	}
	return sol.PublicKey{}
}

// optKey reads an optional public key.
func (r *reader) optKey() *sol.PublicKey {
	if r.u8() == 0 {
		return nil
	}
	k := r.key()
	return &k
}

// discriminator returns the 8-byte Anchor prefix for a name such as "global:proposal_create".
func discriminator(name string) []byte {
	sum := sha256.Sum256([]byte(name))
	return sum[:8]
}
