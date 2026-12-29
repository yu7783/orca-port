package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"orcaport/internal/app"
)

func TestAutostart(t *testing.T) {
	saved := reg
	defer func() { reg = saved }()
	var calls [][]string
	reg = func(args ...string) error { calls = append(calls, args); return nil }
	config := makeConfig(t)
	var out strings.Builder
	if err := autostart(config, true, []string{"on"}, &out); err != nil {
		t.Fatal(err)
	}
	if err := autostart(config, true, []string{"off"}, &out); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || calls[0][0] != "add" || calls[0][3] != "OrcaPort" || !strings.HasSuffix(calls[0][7], `serve`) ||
		calls[1][0] != "query" || calls[2][0] != "delete" {
		t.Fatalf("%q", calls)
	}
	if autostart(config, false, []string{"x"}, &out) == nil {
		t.Fatal("不正な引数")
	}
}

func TestKeyAndDoctor(t *testing.T) {
	config := makeConfig(t)
	dir := filepath.Dir(config)
	key := func(stdin string, args ...string) (string, error) {
		var out strings.Builder
		err := run(context.Background(), append([]string{"-config", config, "key"}, args...), strings.NewReader(stdin), &out, io.Discard)
		return out.String(), err
	}
	const value = "sk-test-0000000000000000abcd"
	if _, err := key("", "set", "p", value); err == nil || strings.Contains(err.Error(), value) {
		t.Fatal("引数の鍵", err)
	}
	if runtime.GOOS == "windows" {
		if out, err := key(value+"\n", "set", "openai"); err != nil || strings.Contains(out, value) {
			t.Fatal(out, err)
		}
		if _, err := key("", "remove", "openai"); err != nil {
			t.Fatal(err)
		}
		if _, err := key("", "list"); err != nil {
			t.Fatal(err)
		}
	}

	// 導入した llama-server がある場所を知らせる
	engine := app.EnginePath(dir)
	os.MkdirAll(filepath.Dir(engine), 0o700)
	os.WriteFile(engine, []byte("x"), 0o700)
	var out strings.Builder
	err := run(context.Background(), []string{"-config", config, "doctor"}, nil, &out, io.Discard)
	if !strings.Contains(out.String(), engine) {
		t.Fatal(err, out.String())
	}

	// -server を省くと導入した llama-server を使う
	second := filepath.Join(dir, "second.json")
	cfg, err := app.LoadConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(context.Background(), []string{"-config", second, "init", "-model", cfg.Engine.Models[0].Path, "-vram", "8000"},
		nil, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, err := app.ReadConfig(second); err != nil || !slices.Contains([]string{engine}, got.Engine.ServerPath) {
		t.Fatal(got.Engine.ServerPath, err)
	}
}
