package trust

import (
	"errors"
	"fmt"
	"time"
)

// Role is what a certificate allows its key to do, and nothing more.
type Role string

const (
	// RoleOperator may send commands. The root key issues it, always with an end.
	RoleOperator Role = "operator"
	// RoleEnrol may only certify devices. The root key issues it.
	RoleEnrol Role = "enrol"
	// RoleDevice may only receive commands and sign results. An enrolment key
	// issues it.
	RoleDevice Role = "device"
)

// MaxOperatorLife is the longest a hub can keep a revoked operator alive by
// withholding the revocation.
const MaxOperatorLife = 30 * 24 * time.Hour

// Certificate binds a public key to a role. Read one only through
// VerifyOperator or VerifyDevice.
type Certificate struct {
	Role     Role
	Issuer   Fingerprint
	Key      *PublicKey
	DeviceID string // devices only
	IssuedAt time.Time
	Expires  time.Time // zero: no end
}

func issue(id *Identity, c Certificate) ([]byte, error) {
	if err := c.check(); err != nil {
		return nil, err
	}
	var w writer
	w.text(string(c.Role))
	w.bytes(id.pub.fp[:])
	w.bytes(c.Key.raw)
	w.text(c.DeviceID)
	w.int(c.IssuedAt.UnixMilli())
	if c.Expires.IsZero() {
		w.int(0)
	} else {
		w.int(c.Expires.UnixMilli())
	}
	return signRecord(id, labelCertificate, w)
}

func IssueOperator(root *Identity, key *PublicKey, now, expires time.Time) ([]byte, error) {
	return issue(root, Certificate{Role: RoleOperator, Key: key, IssuedAt: now, Expires: expires})
}

// IssueEnrol takes a zero expires for a machine token without an end.
func IssueEnrol(root *Identity, key *PublicKey, now, expires time.Time) ([]byte, error) {
	return issue(root, Certificate{Role: RoleEnrol, Key: key, IssuedAt: now, Expires: expires})
}

// IssueDevice runs on the device itself, with the key from its machine token.
func IssueDevice(enrol, device *Identity, deviceID string, now time.Time) ([]byte, error) {
	return issue(enrol, Certificate{
		Role: RoleDevice, Key: device.pub, DeviceID: deviceID, IssuedAt: now,
	})
}

// check holds the rules that do not depend on who signed.
func (c *Certificate) check() error {
	device := c.Role == RoleDevice
	switch {
	case c.Role != RoleOperator && c.Role != RoleEnrol && !device:
		return fmt.Errorf("trust: unknown role %q", c.Role)
	case c.Role == RoleOperator && c.Expires.IsZero():
		return errors.New("trust: an operator certificate needs an end")
	case !c.Expires.IsZero() && !c.Expires.After(c.IssuedAt):
		return errors.New("trust: certificate ends before it starts")
	case c.Role == RoleOperator && c.Expires.Sub(c.IssuedAt) > MaxOperatorLife:
		return errors.New("trust: operator certificate lasts too long")
	case device != (c.DeviceID != "") || len(c.DeviceID) > 128 || !isText(c.DeviceID):
		return errors.New("trust: wrong device id in certificate")
	}
	return nil
}

func verifyCertificate(raw []byte, issuer *PublicKey, role Role, revoked *Revocations, now time.Time) (*Certificate, error) {
	body, sig, err := splitRecord(raw)
	if err != nil {
		return nil, err
	}
	if err := issuer.verify(labelCertificate, body, sig); err != nil {
		return nil, err
	}
	r := reader{rest: body}
	c := &Certificate{Role: Role(r.text())}
	r.fixed(c.Issuer[:])
	key := r.bytes()
	c.DeviceID = r.text()
	c.IssuedAt = time.UnixMilli(r.int())
	if end := r.int(); end != 0 {
		c.Expires = time.UnixMilli(end)
	}
	if err := r.end(); err != nil {
		return nil, err
	}
	if c.Key, err = ParsePublicKey(key); err != nil {
		return nil, err
	}
	if err := c.check(); err != nil {
		return nil, err
	}
	switch {
	case c.Role != role:
		return nil, fmt.Errorf("trust: certificate is for role %s, not %s", c.Role, role)
	case c.Issuer != issuer.fp:
		return nil, errors.New("trust: certificate names another issuer")
	case !c.Expires.IsZero() && !now.Before(c.Expires):
		return nil, fmt.Errorf("trust: %s certificate expired", role)
	case revoked.Has(c.Key.fp):
		return nil, fmt.Errorf("trust: %s key was revoked", role)
	}
	return c, nil
}

// Root is the pinned owner of an account, with the newest revocations known.
type Root struct {
	Key     *PublicKey
	Revoked *Revocations
}

// NewRoot accepts a root key from anywhere, because the pin decides.
func NewRoot(pin Fingerprint, key []byte) (*Root, error) {
	k, err := ParsePublicKey(key)
	if err != nil {
		return nil, err
	}
	if k.fp != pin {
		return nil, errors.New("trust: root key does not match the pinned fingerprint")
	}
	return &Root{Key: k}, nil
}

// RevocationSeq is the number of the newest list known, or 0.
func (r *Root) RevocationSeq() int64 { return r.Revoked.seq() }

func (r *Root) VerifyOperator(cert []byte, now time.Time) (*Certificate, error) {
	return verifyCertificate(cert, r.Key, RoleOperator, r.Revoked, now)
}

func (r *Root) VerifyEnrol(cert []byte, now time.Time) (*Certificate, error) {
	return verifyCertificate(cert, r.Key, RoleEnrol, r.Revoked, now)
}

// VerifyDevice checks root -> enrolment key -> device.
func (r *Root) VerifyDevice(enrolCert, deviceCert []byte, now time.Time) (*Certificate, error) {
	enrol, err := verifyCertificate(enrolCert, r.Key, RoleEnrol, r.Revoked, now)
	if err != nil {
		return nil, err
	}
	return verifyCertificate(deviceCert, enrol.Key, RoleDevice, r.Revoked, now)
}

// Revocations is the root-signed list of keys that no longer count.
type Revocations struct {
	Seq  int64
	keys map[Fingerprint]struct{}
}

const maxRevocations = 4096

// Has is false on a nil list: nothing has been revoked yet.
func (l *Revocations) Has(fp Fingerprint) bool {
	if l == nil {
		return false
	}
	_, ok := l.keys[fp]
	return ok
}

func (l *Revocations) seq() int64 {
	if l == nil {
		return 0
	}
	return l.Seq
}

func IssueRevocations(root *Identity, seq int64, keys []Fingerprint) ([]byte, error) {
	if seq < 1 || len(keys) > maxRevocations {
		return nil, errors.New("trust: bad revocation list")
	}
	var w writer
	w.bytes(root.pub.fp[:])
	w.int(seq)
	joined := make([]byte, 0, len(keys)*FingerprintSize)
	for _, fp := range keys {
		joined = append(joined, fp[:]...)
	}
	w.bytes(joined)
	return signRecord(root, labelRevocations, w)
}

// UpdateRevocations replaces the list with a newer one. An older list, or a
// different one under the same number, is refused, so nobody can undo a
// revocation this device has seen.
func (r *Root) UpdateRevocations(raw []byte) error {
	body, sig, err := splitRecord(raw)
	if err != nil {
		return err
	}
	if err := r.Key.verify(labelRevocations, body, sig); err != nil {
		return err
	}
	rd := reader{rest: body}
	var issuer Fingerprint
	rd.fixed(issuer[:])
	next := &Revocations{Seq: rd.int(), keys: map[Fingerprint]struct{}{}}
	joined := rd.bytes()
	if err := rd.end(); err != nil {
		return err
	}
	if issuer != r.Key.fp || len(joined)%FingerprintSize != 0 || len(joined) > maxRevocations*FingerprintSize {
		return errEncoding
	}
	for ; len(joined) > 0; joined = joined[FingerprintSize:] {
		next.keys[Fingerprint(joined[:FingerprintSize])] = struct{}{}
	}
	if next.Seq <= r.Revoked.seq() {
		return fmt.Errorf("trust: revocation list %d is not newer than %d", next.Seq, r.Revoked.seq())
	}
	r.Revoked = next
	return nil
}
