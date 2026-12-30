// Package trust holds the key, certificate, and message formats of Fleet
// protocol 2 (docs/rfcs/user-held-keys.zh.md). A device pins the fingerprint of
// its owner's root key and decides alone what to execute; the hub only carries
// these bytes. packages/fleet-tool/trust.mjs is the JavaScript counterpart, and
// both must read packages/fleet-tool/trust-vectors.json.
//
// Every operation is hybrid: a signature needs Ed25519 and ML-DSA-65, and
// encryption combines X25519 with ML-KEM-768. Breaking one family is not enough.
package trust

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	SeedSize        = 32
	FingerprintSize = sha256.Size
	SignatureSize   = ed25519.SignatureSize + mldsa.MLDSA65SignatureSize
	// PublicKeySize covers Ed25519, ML-DSA-65, and X-Wing (ML-KEM-768, X25519).
	PublicKeySize = signKeySize + boxKeySize
	signKeySize   = ed25519.PublicKeySize + mldsa.MLDSA65PublicKeySize
	boxKeySize    = 1184 + 32

	// Version is the first byte of everything sealed.
	Version = 2

	// MachineTokenPrefix starts every machine token.
	MachineTokenPrefix = "flt_2m."
)

// Labels keep a signature made for one purpose from being valid for another.
const (
	labelCertificate = "fleet/2 certificate"
	labelRevocations = "fleet/2 revocations"
	labelCommand     = "fleet/2 command"
	labelResult      = "fleet/2 result"
	labelLogin       = "fleet/2 hub login"
)

type Fingerprint [FingerprintSize]byte

func (f Fingerprint) String() string { return base64.RawURLEncoding.EncodeToString(f[:]) }

// Identity is every private key derived from one seed. Keep one seed per role.
type Identity struct {
	ed    ed25519.PrivateKey
	mldsa *mldsa.PrivateKey
	box   hpke.PrivateKey
	pub   *PublicKey
}

// PublicKey verifies hybrid signatures and receives encrypted messages. Its
// fingerprint covers both parts: otherwise somebody could pair a known signing
// key with an encryption key of their own and read along.
type PublicKey struct {
	raw   []byte
	ed    ed25519.PublicKey
	mldsa *mldsa.PublicKey
	box   hpke.PublicKey
	fp    Fingerprint
}

func NewSeed() []byte {
	seed := make([]byte, SeedSize)
	rand.Read(seed) // never fails; crypto/rand aborts the program instead
	return seed
}

func NewIdentity(seed []byte) (*Identity, error) {
	if len(seed) != SeedSize {
		return nil, fmt.Errorf("trust: seed must be %d bytes", SeedSize)
	}
	var keys [3][]byte
	for i, info := range []string{"fleet/2 ed25519", "fleet/2 ml-dsa-65", "fleet/2 x-wing"} {
		key, err := hkdf.Key(sha256.New, seed, nil, info, 32)
		if err != nil {
			return nil, err
		}
		keys[i] = key
	}
	id := &Identity{ed: ed25519.NewKeyFromSeed(keys[0])}
	var err error
	if id.mldsa, err = mldsa.NewPrivateKey(mldsa.MLDSA65(), keys[1]); err != nil {
		return nil, err
	}
	if id.box, err = hpke.MLKEM768X25519().NewPrivateKey(keys[2]); err != nil {
		return nil, err
	}
	id.pub, err = ParsePublicKey(slices.Concat(
		id.ed.Public().(ed25519.PublicKey), id.mldsa.PublicKey().Bytes(), id.box.PublicKey().Bytes()))
	return id, err
}

func (id *Identity) Public() *PublicKey       { return id.pub }
func (id *Identity) Fingerprint() Fingerprint { return id.pub.fp }

func (id *Identity) sign(label string, message []byte) ([]byte, error) {
	m := labelled(label, message)
	pq, err := id.mldsa.Sign(nil, m, nil)
	if err != nil {
		return nil, err
	}
	return append(ed25519.Sign(id.ed, m), pq...), nil
}

func ParsePublicKey(raw []byte) (*PublicKey, error) {
	if len(raw) != PublicKeySize {
		return nil, fmt.Errorf("trust: public key must be %d bytes", PublicKeySize)
	}
	raw = bytes.Clone(raw)
	pq, err := mldsa.NewPublicKey(mldsa.MLDSA65(), raw[ed25519.PublicKeySize:signKeySize])
	if err != nil {
		return nil, err
	}
	box, err := hpke.MLKEM768X25519().NewPublicKey(raw[signKeySize:])
	if err != nil {
		return nil, err
	}
	return &PublicKey{
		raw:   raw,
		ed:    ed25519.PublicKey(raw[:ed25519.PublicKeySize]),
		mldsa: pq,
		box:   box,
		fp:    sha256.Sum256(labelled("fleet/2 key", raw)),
	}, nil
}

func (k *PublicKey) Bytes() []byte            { return bytes.Clone(k.raw) }
func (k *PublicKey) Fingerprint() Fingerprint { return k.fp }

var errSignature = errors.New("trust: bad signature")

func (k *PublicKey) verify(label string, message, signature []byte) error {
	if len(signature) != SignatureSize {
		return errSignature
	}
	m := labelled(label, message)
	if !ed25519.Verify(k.ed, m, signature[:ed25519.SignatureSize]) ||
		mldsa.Verify(k.mldsa, m, signature[ed25519.SignatureSize:], nil) != nil {
		return errSignature
	}
	return nil
}

func labelled(label string, message []byte) []byte {
	return append(append([]byte(label), 0), message...)
}

// MachineToken is what a new device is given: the enrolment seed, and the
// fingerprint of the root key it must pin. It can enrol devices, never drive one.
func MachineToken(enrolSeed []byte, root Fingerprint) (string, error) {
	if len(enrolSeed) != SeedSize {
		return "", fmt.Errorf("trust: seed must be %d bytes", SeedSize)
	}
	enc := base64.RawURLEncoding.EncodeToString
	return MachineTokenPrefix + enc(enrolSeed) + "." + enc(root[:]) + "." + enc(tokenChecksum(enrolSeed, root[:])), nil
}

func ParseMachineToken(token string) (enrolSeed []byte, root Fingerprint, err error) {
	bad := errors.New("trust: not a machine token, or it was copied incompletely")
	rest, ok := strings.CutPrefix(strings.TrimSpace(token), MachineTokenPrefix)
	parts := strings.Split(rest, ".")
	if !ok || len(parts) != 3 {
		return nil, root, bad
	}
	var raw [3][]byte
	for i, part := range parts {
		if raw[i], err = base64.RawURLEncoding.Strict().DecodeString(part); err != nil {
			return nil, root, bad
		}
	}
	if len(raw[0]) != SeedSize || len(raw[1]) != FingerprintSize ||
		subtle.ConstantTimeCompare(raw[2], tokenChecksum(raw[0], raw[1])) != 1 {
		return nil, root, bad
	}
	return raw[0], Fingerprint(raw[1]), nil
}

func tokenChecksum(seed, root []byte) []byte {
	sum := sha256.Sum256(labelled("fleet/2 machine token", append(bytes.Clone(seed), root...)))
	return sum[:4]
}

// SignLogin proves possession of a key to one hub. It says nothing to any
// device, and the origin stops another hub from passing it on.
func SignLogin(id *Identity, root Fingerprint, origin string, at time.Time) ([]byte, error) {
	var body writer
	body.bytes(root[:])
	body.bytes(id.pub.fp[:])
	body.text(origin)
	body.int(at.UnixMilli())
	return id.sign(labelLogin, body)
}
