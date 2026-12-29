// Command signtool は更新の署名鍵を作り、SHA256SUMS に署名する。
// 秘密鍵はリポジトリや CI に置かない。扱い方は installer/README.md。
//
//	go run ./scripts/signtool keygen <秘密鍵の保存先>
//	go run ./scripts/signtool sign <秘密鍵> <SHA256SUMS>
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "エラー:", err)
		os.Exit(1)
	}
}

func run(args []string, out io.Writer) error {
	switch {
	case len(args) == 2 && args[0] == "keygen":
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(args[1], os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(f, base64.StdEncoding.EncodeToString(priv.Seed()))
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		fmt.Fprintf(out, "公開鍵(ORCAPORT_UPDATE_PUBKEY に設定する): %s\n", base64.StdEncoding.EncodeToString(pub))
		return nil
	case len(args) == 3 && args[0] == "sign":
		b, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return errors.New("秘密鍵の形式が違います")
		}
		data, err := os.ReadFile(args[2])
		if err != nil {
			return err
		}
		priv := ed25519.NewKeyFromSeed(seed)
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data))
		if err := os.WriteFile(args[2]+".sig", []byte(sig+"\n"), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s.sig を作りました(公開鍵 %s)\n", args[2], base64.StdEncoding.EncodeToString(priv.Public().(ed25519.PublicKey)))
		return nil
	}
	return errors.New("使い方: signtool keygen <保存先> | sign <秘密鍵> <SHA256SUMS>")
}
