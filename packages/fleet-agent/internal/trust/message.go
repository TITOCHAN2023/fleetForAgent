package trust

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hpke"
	"crypto/rand"
	"errors"
	"fmt"
	"time"
)

const (
	// MaxCommandLife bounds how long a device must remember a command ID.
	MaxCommandLife = 10 * time.Minute
	// ClockSkew is how far an operator's clock may run ahead of the device's.
	ClockSkew = 2 * time.Minute

	encapsulatedSize = 1088 + 32
	replyKeySize     = 32
	replyNonceSize   = 12
	gcmTagSize       = 16
)

type MessageID [16]byte

func NewMessageID() (id MessageID) {
	rand.Read(id[:])
	return id
}

// Command is one instruction from an operator to one device.
type Command struct {
	ID       MessageID
	Type     string
	Payload  []byte
	IssuedAt time.Time
	Expires  time.Time
	// RevocationSeq is the newest list the operator knows. A device that is
	// behind asks for the list before it executes.
	RevocationSeq int64
	// Operator is set by OpenCommand.
	Operator *Certificate
}

// Reply encrypts results for the sender of one command. Only the device that
// could open the command, and the operator that sealed it, can derive the key.
type Reply struct {
	id     MessageID
	device Fingerprint
	aead   cipher.AEAD
}

func commandInfo(device Fingerprint) []byte { return labelled(labelCommand, device[:]) }

// SealCommand signs cmd with the operator key and encrypts it to the device.
// It needs nothing from the device, so the device may be asleep.
func SealCommand(operator *Identity, operatorCert []byte, root Fingerprint, device *Certificate, cmd Command) ([]byte, *Reply, error) {
	if device.Role != RoleDevice {
		return nil, nil, errors.New("trust: commands go to devices only")
	}
	if !isText(cmd.Type) {
		return nil, nil, errors.New("trust: bad command type")
	}
	var body writer
	body.bytes(root[:])
	body.text(device.DeviceID)
	body.bytes(device.Key.fp[:])
	body.bytes(operator.pub.fp[:])
	body.bytes(cmd.ID[:])
	body.int(cmd.IssuedAt.UnixMilli())
	body.int(cmd.Expires.UnixMilli())
	body.int(cmd.RevocationSeq)
	body.text(cmd.Type)
	body.bytes(cmd.Payload)
	signed, err := signRecord(operator, labelCommand, body)
	if err != nil {
		return nil, nil, err
	}
	var plain writer
	plain.bytes(operatorCert)
	plain.bytes(signed)

	enc, sender, err := hpke.NewSender(device.Key.box, hpke.HKDFSHA256(), hpke.AES256GCM(), commandInfo(device.Key.fp))
	if err != nil {
		return nil, nil, err
	}
	ct, err := sender.Seal(nil, plain)
	if err != nil {
		return nil, nil, err
	}
	secret, err := sender.Export(labelResult, replyKeySize)
	if err != nil {
		return nil, nil, err
	}
	reply, err := newReply(secret, cmd.ID, device.Key.fp)
	return append(append([]byte{Version}, enc...), ct...), reply, err
}

// OpenCommand returns a command only if an operator certified by root signed it
// for this device and it is still current. The caller must still refuse an ID it
// has seen before, compare RevocationSeq, and apply the local permission.
func OpenCommand(device *Identity, deviceID string, root *Root, sealed []byte, now time.Time) (*Command, *Reply, error) {
	if len(sealed) < 1+encapsulatedSize || sealed[0] != Version {
		return nil, nil, errEncoding
	}
	enc, ct := sealed[1:1+encapsulatedSize], sealed[1+encapsulatedSize:]
	rcpt, err := hpke.NewRecipient(enc, device.box, hpke.HKDFSHA256(), hpke.AES256GCM(), commandInfo(device.pub.fp))
	if err != nil {
		return nil, nil, err
	}
	plain, err := rcpt.Open(nil, ct)
	if err != nil {
		return nil, nil, err
	}
	outer := reader{rest: plain}
	cert, signed := outer.bytes(), outer.bytes()
	if err := outer.end(); err != nil {
		return nil, nil, err
	}
	operator, err := root.VerifyOperator(cert, now)
	if err != nil {
		return nil, nil, err
	}
	body, sig, err := splitRecord(signed)
	if err != nil {
		return nil, nil, err
	}
	if err := operator.Key.verify(labelCommand, body, sig); err != nil {
		return nil, nil, err
	}

	r := reader{rest: body}
	var account, target, sender Fingerprint
	cmd := &Command{Operator: operator}
	r.fixed(account[:])
	id := r.text()
	r.fixed(target[:])
	r.fixed(sender[:])
	r.fixed(cmd.ID[:])
	cmd.IssuedAt = time.UnixMilli(r.int())
	cmd.Expires = time.UnixMilli(r.int())
	cmd.RevocationSeq = r.int()
	cmd.Type = r.text()
	cmd.Payload = r.bytes()
	if err := r.end(); err != nil {
		return nil, nil, err
	}
	switch {
	case account != root.Key.fp || id != deviceID || target != device.pub.fp || sender != operator.Key.fp:
		return nil, nil, errors.New("trust: command is addressed to someone else")
	case !cmd.Expires.After(cmd.IssuedAt) || cmd.Expires.Sub(cmd.IssuedAt) > MaxCommandLife:
		return nil, nil, errors.New("trust: command has a bad lifetime")
	case !now.Before(cmd.Expires):
		return nil, nil, errors.New("trust: command expired; check the clocks of both machines")
	case cmd.IssuedAt.Sub(now) > ClockSkew:
		return nil, nil, errors.New("trust: command comes from the future; check the clocks of both machines")
	}
	secret, err := rcpt.Export(labelResult, replyKeySize)
	if err != nil {
		return nil, nil, err
	}
	reply, err := newReply(secret, cmd.ID, device.pub.fp)
	return cmd, reply, err
}

func newReply(secret []byte, id MessageID, device Fingerprint) (*Reply, error) {
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	return &Reply{id: id, device: device, aead: aead}, err
}

// Result is one part of a device's answer.
type Result struct {
	Final   bool
	Payload []byte
}

// AnswerWriter seals the parts of one answer. Answering the same command again
// takes a new writer.
type AnswerWriter struct {
	reply  *Reply
	device *Identity
	answer MessageID
	next   int64
	done   bool
}

func (p *Reply) Writer(device *Identity) (*AnswerWriter, error) {
	if device.pub.fp != p.device {
		return nil, errors.New("trust: another device's reply")
	}
	return &AnswerWriter{reply: p, device: device, answer: NewMessageID()}, nil
}

func (a *AnswerWriter) Seal(res Result) ([]byte, error) {
	if a.done {
		return nil, errors.New("trust: the answer has ended")
	}
	var body writer
	body.bytes(a.reply.device[:])
	body.bytes(a.reply.id[:])
	body.bytes(a.answer[:])
	body.int(a.next)
	final := int64(0)
	if res.Final {
		final = 1
	}
	body.int(final)
	body.bytes(res.Payload)
	signed, err := signRecord(a.device, labelResult, body)
	if err != nil {
		return nil, err
	}
	a.next++
	a.done = res.Final
	// Random nonces: every answer to a command uses the same key.
	out := make([]byte, 1+replyNonceSize, 1+replyNonceSize+len(signed)+gcmTagSize)
	out[0] = Version
	rand.Read(out[1:])
	return a.reply.aead.Seal(out, out[1:], signed, nil), nil
}

// AnswerReader accepts the parts of one answer in order, so the hub cannot
// reorder them or mix two answers. An answer is complete only when Done says so.
type AnswerReader struct {
	reply  *Reply
	device *PublicKey
	answer MessageID
	next   int64
	done   bool
}

func (p *Reply) Reader(device *PublicKey) (*AnswerReader, error) {
	if device.fp != p.device {
		return nil, errors.New("trust: another device's reply")
	}
	return &AnswerReader{reply: p, device: device}, nil
}

func (a *AnswerReader) Done() bool { return a.done }

// Open leaves the reader unchanged when it returns an error.
func (a *AnswerReader) Open(sealed []byte) (*Result, error) {
	if len(sealed) < 1+replyNonceSize || sealed[0] != Version {
		return nil, errEncoding
	}
	signed, err := a.reply.aead.Open(nil, sealed[1:1+replyNonceSize], sealed[1+replyNonceSize:], nil)
	if err != nil {
		return nil, fmt.Errorf("trust: result: %w", err)
	}
	body, sig, err := splitRecord(signed)
	if err != nil {
		return nil, err
	}
	if err := a.device.verify(labelResult, body, sig); err != nil {
		return nil, err
	}
	r := reader{rest: body}
	var from Fingerprint
	var id, answer MessageID
	r.fixed(from[:])
	r.fixed(id[:])
	r.fixed(answer[:])
	index := r.int()
	final := r.int()
	res := &Result{Final: final == 1, Payload: r.bytes()}
	if err := r.end(); err != nil {
		return nil, err
	}
	switch {
	case from != a.reply.device || id != a.reply.id || final > 1:
		return nil, errors.New("trust: result belongs to another command")
	case a.next > 0 && answer != a.answer:
		return nil, errors.New("trust: result belongs to another answer")
	case a.done || index != a.next:
		return nil, errors.New("trust: result is out of order")
	}
	a.answer = answer
	a.next++
	a.done = res.Final
	return res, nil
}
