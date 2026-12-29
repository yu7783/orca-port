package apikey

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"orcaport/internal/cloud"
	"orcaport/internal/secret"
)

const key = "sk-test-abcdefgh1234"

func TestKeys(t *testing.T) {
	t.Setenv("ORCA_TEST_KEY", "env-key-000000009999")
	m := New(secret.NewMemory(), nil)
	var prompt strings.Builder
	in := strings.NewReader(key + "\r\n残り")
	if err := m.Register("openai", in, &prompt); err != nil {
		t.Fatal(err)
	}
	if v, _ := m.Key("openai"); v != key || strings.Contains(prompt.String(), "abcd") {
		t.Fatal("登録")
	}
	i, _ := m.Viewer().Status("openai")
	if !i.Registered || i.Last4 != "1234" || i.Source != "store" {
		t.Fatalf("%+v", i)
	}
	for _, bad := range []string{"short", "has space inside here", "日本語のキーです日本語"} {
		if err := m.Register("x", strings.NewReader(bad), io.Discard); err == nil || strings.Contains(err.Error(), bad) {
			t.Error(bad, err)
		}
	}
	if err := m.Register("../x", strings.NewReader(key), io.Discard); err == nil {
		t.Error("名前")
	}
	env := New(secret.NewMemory(), map[string]string{"openai": "ORCA_TEST_KEY"})
	if i, _ := env.Status("openai"); i.Source != "env" || i.Last4 != "9999" {
		t.Errorf("%+v", i)
	}
	if _, err := New(secret.NewMemory(), nil).Key("openai"); err == nil {
		t.Error("明示していない環境変数は読まない")
	}
	m.Remove("openai")
	if i, _ := m.Status("openai"); i.Registered {
		t.Error("削除")
	}
}

func TestVerify(t *testing.T) {
	var paths []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Header.Get("x-api-key") != key && r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(401)
		}
	}))
	defer s.Close()
	m := New(secret.NewMemory(), nil)
	m.Register("p", strings.NewReader(key), io.Discard)
	for _, k := range []cloud.Kind{cloud.Anthropic, cloud.OpenRouter, cloud.Compatible} {
		p := cloud.Provider{Name: "p", Kind: k, BaseURL: s.URL, AllowInsecureLoopback: true}
		if err := m.Verify(context.Background(), p, nil); err != nil {
			t.Fatal(k, err)
		}
	}
	if strings.Join(paths, ",") != "GET /v1/models,GET /key,GET /models" {
		t.Fatal(paths)
	}
	m.Register("p", strings.NewReader("wrong-key-123456"), io.Discard)
	err := m.Verify(context.Background(), cloud.Provider{Name: "p", Kind: cloud.Compatible, BaseURL: s.URL, AllowInsecureLoopback: true}, nil)
	if err == nil || strings.Contains(err.Error(), "wrong-key") {
		t.Fatal(err)
	}
}
