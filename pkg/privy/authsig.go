// Authorization signatures. Privy wants the request (version, method, URL, body
// and privy- headers) as RFC 8785 canonical JSON, signed with ECDSA P-256 over
// SHA-256 and sent base64 encoded. P256Key signs with a key held in memory;
// any other Signer (a KMS, the signer service) can stand in for it.

package privy

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// authKeyPrefix is the prefix Privy puts in front of authorization private keys it hands out.
const authKeyPrefix = "wallet-auth:"

// Signer signs a Privy signature payload and returns the base64 signature.
type Signer interface {
	Sign(ctx context.Context, payload []byte) (string, error)
}

// P256Key is an authorization private key held in memory.
type P256Key struct {
	key *ecdsa.PrivateKey
}

// ParseAuthorizationKey reads a Privy authorization private key, with or without its "wallet-auth:" prefix.
func ParseAuthorizationKey(s string) (*P256Key, error) {
	der, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), authKeyPrefix))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidAuthKey, err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidAuthKey, err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: not a P-256 key", ErrInvalidAuthKey)
	}
	return &P256Key{key: key}, nil
}

// GenerateAuthorizationKey makes a new P-256 key and returns it with its private key in Privy's format.
func GenerateAuthorizationKey() (*P256Key, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, "", err
	}
	return &P256Key{key: key}, authKeyPrefix + base64.StdEncoding.EncodeToString(der), nil
}

// Sign signs the payload with ECDSA P-256 over SHA-256 and returns the DER signature in base64.
func (k *P256Key) Sign(_ context.Context, payload []byte) (string, error) {
	digest := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, k.key, digest[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// PublicKey returns the public key in the base64 DER form Privy uses for owners and key quorums.
func (k *P256Key) PublicKey() (string, error) {
	der, err := x509.MarshalPKIXPublicKey(&k.key.PublicKey)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(der), nil
}

// SignaturePayload returns the canonical JSON Privy expects to be signed for a request.
func SignaturePayload(method, fullURL string, body []byte, privyHeaders map[string]string) ([]byte, error) {
	payload := map[string]any{
		"version": 1,
		"method":  strings.ToUpper(method),
		"url":     strings.TrimRight(fullURL, "/"),
		"headers": privyHeaders,
	}
	if len(body) > 0 {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("privy: decode body for signing: %w", err)
		}
		payload["body"] = v
	}
	return CanonicalJSON(payload)
}

// CanonicalJSON writes a value as RFC 8785 canonical JSON: sorted keys, no spaces, fixed number and string forms.
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := writeCanonical(&buf, generic); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeCanonical writes one decoded JSON value in canonical form.
func writeCanonical(buf *bytes.Buffer, v any) error {
	switch t := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		buf.WriteString(strconv.FormatBool(t))
	case json.Number:
		s, err := canonicalNumber(t)
		if err != nil {
			return err
		}
		buf.WriteString(s)
	case string:
		writeCanonicalString(buf, t)
	case []any:
		buf.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonical(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return lessUTF16(keys[i], keys[j]) })
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalString(buf, k)
			buf.WriteByte(':')
			if err := writeCanonical(buf, t[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("privy: cannot canonicalize %T", v)
	}
	return nil
}

// canonicalNumber formats a number the way JavaScript prints it, as RFC 8785 requires.
func canonicalNumber(n json.Number) (string, error) {
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
		return "", fmt.Errorf("privy: number %q cannot be canonicalized", n)
	}
	if f == 0 {
		return "0", nil
	}
	abs := math.Abs(f)
	if abs >= 1e-6 && abs < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64), nil
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exp, _ := strings.Cut(s, "e")
	sign := exp[:1]
	digits := strings.TrimLeft(exp[1:], "0")
	if digits == "" {
		digits = "0"
	}
	return mantissa + "e" + sign + digits, nil
}

// writeCanonicalString writes a string escaping only what JSON requires.
func writeCanonicalString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

// lessUTF16 orders two strings by their UTF-16 code units, as RFC 8785 sorts keys.
func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}
