package push

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"orcaport/internal/secret"
)

func dec(t *testing.T, s string) []byte {
	t.Helper()
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const (
	uaPrivate = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
	uaPublic  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	uaAuth    = "BTBZMqHH6r4Tts7J_aSIgg"
)

// RFC 8291 付録の値
func TestRFC8291(t *testing.T) {
	ua, err := ecdh.P256().NewPublicKey(dec(t, uaPublic))
	if err != nil {
		t.Fatal(err)
	}
	as, err := ecdh.P256().NewPrivateKey(dec(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	plain := dec(t, "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24")
	got, err := encrypt(plain, ua, dec(t, uaAuth), as, dec(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64.EncodeToString(got) != want {
		t.Fatal(b64.EncodeToString(got))
	}
}

// decrypt は端末側の復号。
func decrypt(t *testing.T, body []byte) message {
	t.Helper()
	ua, _ := ecdh.P256().NewPrivateKey(dec(t, uaPrivate))
	salt, as := body[:16], body[21:86]
	pub, err := ecdh.P256().NewPublicKey(as)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := ua.ECDH(pub)
	ikm, _ := hkdf.Key(sha256.New, shared, dec(t, uaAuth), "WebPush: info\x00"+string(ua.PublicKey().Bytes())+string(as), 32)
	cek, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(cek)
	gcm, _ := cipher.NewGCM(block)
	plain, err := gcm.Open(nil, nonce, body[86:], nil)
	if err != nil {
		t.Fatal(err)
	}
	var m message
	if err := json.Unmarshal(plain[:len(plain)-1], &m); err != nil {
		t.Fatal(err)
	}
	return m
}

type fake struct {
	status int
	reqs   []*http.Request
	bodies [][]byte
}

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	f.reqs, f.bodies = append(f.reqs, r), append(f.bodies, b)
	h := http.Header{}
	if f.status == 302 {
		h.Set("Location", "https://127.0.0.1/")
	}
	return &http.Response{StatusCode: f.status, Header: h, Body: io.NopCloser(&bytes.Buffer{}), Request: r}, nil
}

func setup(t *testing.T) (*Service, *fake, *time.Time, map[string]bool) {
	t.Helper()
	f := &fake{status: 201}
	now := time.Unix(1_800_000_000, 0)
	active := map[string]bool{"aa": true, "bb": true}
	s, err := New(Options{Store: secret.NewMemory(), Active: func(id string) bool { return active[id] },
		Now: func() time.Time { return now }, transport: f})
	if err != nil {
		t.Fatal(err)
	}
	return s, f, &now, active
}

func sub(k ...Kind) Subscription {
	return Subscription{Endpoint: "https://fcm.googleapis.com/fcm/send/abc", P256dh: uaPublic, Auth: uaAuth, Kinds: k}
}

func TestSendBatchAndVAPID(t *testing.T) {
	s, f, now, _ := setup(t)
	ctx := context.Background()
	if err := s.Subscribe("aa", sub(Done, Failed, Hot)); err != nil {
		t.Fatal(err)
	}
	s.Notify(Done, "秘密の束")
	s.Notify(Done, "秘密の束")
	s.Notify(Failed, "")
	s.Notify(Budget, "") // 選んでいない
	s.Flush(ctx)
	if len(f.reqs) != 0 {
		t.Fatal("まとめずに送った")
	}
	*now = now.Add(batchWait)
	s.Flush(ctx)
	if len(f.reqs) != 1 {
		t.Fatal(len(f.reqs))
	}
	if m := decrypt(t, f.bodies[0]); m.Body != "完了 2件、失敗 1件" {
		t.Fatal(m.Body)
	}
	r := f.reqs[0]
	if r.Header.Get("Content-Encoding") != "aes128gcm" || r.Header.Get("TTL") == "" {
		t.Fatal(r.Header)
	}
	token, k, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "vapid t="), ", k=")
	p := strings.Split(token, ".")
	if !ok || len(p) != 3 || k != s.PublicKey() {
		t.Fatal(r.Header)
	}
	sig, sum := dec(t, p[2]), sha256.Sum256([]byte(p[0]+"."+p[1]))
	if !ecdsa.Verify(&s.key.key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("署名")
	}
	if !strings.Contains(string(dec(t, p[1])), `"aud":"https://fcm.googleapis.com"`) {
		t.Fatal(string(dec(t, p[1])))
	}

	// 間隔を空ける。高温は繰り返さない。名前は許した場合だけ。
	named := sub(Done, Hot)
	named.ShowNames = true
	s.Subscribe("aa", named)
	s.Notify(Hot, "")
	*now = now.Add(batchWait)
	s.Flush(ctx)
	if len(f.reqs) != 1 {
		t.Fatal("連発")
	}
	s.Notify(Hot, "")
	s.Notify(Done, "束A\u202e")
	*now = now.Add(minInterval)
	s.Flush(ctx)
	if m := decrypt(t, f.bodies[1]); m.Body != "完了 1件、GPUが高温です(束A)" || f.reqs[1].Header.Get("Urgency") != "high" {
		t.Fatal(m.Body)
	}
}

func TestRemovalAndRetry(t *testing.T) {
	s, f, now, active := setup(t)
	ctx := context.Background()
	fire := func() {
		s.Notify(Done, "")
		*now = now.Add(time.Hour)
		s.Flush(ctx)
	}
	for _, status := range []int{404, 410} {
		s.Subscribe("aa", sub(Done))
		f.status = status
		fire()
		if _, ok := s.Get("aa"); ok {
			t.Fatal("消えない", status)
		}
	}
	s.Subscribe("aa", sub(Done))
	f.status, f.reqs = 503, nil
	s.Notify(Done, "")
	for range 10 {
		*now = now.Add(2 * time.Hour)
		s.Flush(ctx)
	}
	if len(f.reqs) != maxRetries+1 {
		t.Fatal("再送の回数", len(f.reqs))
	}
	f.status, f.reqs = 302, nil
	fire()
	if len(f.reqs) != 1 {
		t.Fatal("リダイレクトを追った", len(f.reqs))
	}
	f.status, f.reqs = 201, nil
	active["aa"] = false
	fire()
	if _, ok := s.Get("aa"); ok || len(f.reqs) != 0 {
		t.Fatal("失効した端末に送った")
	}
	if err := s.Subscribe("aa", sub(Done)); err == nil {
		t.Fatal("失効後に登録")
	}
}

func TestSSRF(t *testing.T) {
	s, _, _, _ := setup(t)
	for _, e := range []string{
		"http://fcm.googleapis.com/x", "https://127.0.0.1/x", "https://localhost/x", "https://192.168.1.1/x",
		"https://evil.example/x", "https://fcm.googleapis.com.evil.example/x", "https://u@fcm.googleapis.com/x",
		"https://fcm.googleapis.com:8443/x", "https://push.apple.com.evil/x", "https://.push.apple.com/x", "https://[::1]/x", "",
	} {
		v := sub(Done)
		v.Endpoint = e
		if err := s.Subscribe("aa", v); !errors.Is(err, ErrEndpoint) {
			t.Fatal(e, err)
		}
	}
	for _, e := range []string{"https://web.push.apple.com/x", "https://updates.push.services.mozilla.com/x", "https://wns2.notify.windows.com/w?t=1"} {
		v := sub(Done)
		v.Endpoint = e
		if err := s.Subscribe("aa", v); err != nil {
			t.Fatal(e, err)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "192.168.0.1", "172.16.0.1", "169.254.169.254", "100.100.100.100",
		"0.0.0.0", "255.255.255.255", "224.0.0.1", "::1", "fd00::1", "fe80::1", "::ffff:127.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::"} {
		if publicIP(netip.MustParseAddr(ip)) || control("tcp", netip.AddrPortFrom(netip.MustParseAddr(ip), 443).String(), nil) == nil {
			t.Fatal(ip)
		}
	}
	for _, ip := range []string{"142.250.1.1", "2607:f8b0::1"} {
		if !publicIP(netip.MustParseAddr(ip)) {
			t.Fatal(ip)
		}
	}
	bad := sub(Done)
	bad.Auth = "AAAA"
	if s.Subscribe("aa", bad) == nil || s.Subscribe("aa", sub("other")) == nil {
		t.Fatal("不正な購読")
	}
}
