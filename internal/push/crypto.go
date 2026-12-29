package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

var b64 = base64.RawURLEncoding

const (
	recordSize = 4096
	maxPayload = 3000
)

// encrypt は RFC 8291 の aes128gcm 本文を作る。sender と salt は1通ごとに新しくする。
func encrypt(plain []byte, ua *ecdh.PublicKey, authSecret []byte, sender *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plain) > maxPayload {
		return nil, errors.New("push: 本文が長すぎます")
	}
	shared, err := sender.ECDH(ua)
	if err != nil {
		return nil, err
	}
	as := sender.PublicKey().Bytes()
	info := slices.Concat([]byte("WebPush: info\x00"), ua.Bytes(), as)
	ikm, err := hkdf.Key(sha256.New, shared, authSecret, string(info), 32)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(salt)
	out = binary.BigEndian.AppendUint32(out, recordSize)
	out = append(out, byte(len(as)))
	out = append(out, as...)
	// 0x02 は最後のレコードの印
	return gcm.Seal(out, nonce, append(slices.Clone(plain), 2), nil), nil
}

type vapid struct {
	key    *ecdsa.PrivateKey
	public string
}

func newVAPID(scalar []byte) (vapid, error) {
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), scalar)
	if err != nil {
		return vapid{}, err
	}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		return vapid{}, err
	}
	return vapid{key, b64.EncodeToString(pub)}, nil
}

// header は RFC 8292 の Authorization ヘッダーを作る。audience は送り先の origin。
func (v vapid) header(audience, subject string, now time.Time) (string, error) {
	claims, err := json.Marshal(map[string]any{"aud": audience, "exp": now.Add(12 * time.Hour).Unix(), "sub": subject})
	if err != nil {
		return "", err
	}
	signing := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, v.key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return "vapid t=" + signing + "." + b64.EncodeToString(sig) + ", k=" + v.public, nil
}
