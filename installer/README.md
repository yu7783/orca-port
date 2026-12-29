# 配布

## 作り方

PowerShell 7 で実行します。

```powershell
pwsh scripts/build.ps1 -Version 0.1.0
```

`dist/` に zip、`SHA256SUMS`、インストーラー(Inno Setup 6 の `ISCC.exe` がある場合)ができます。
`dist/` はコミットしません。

## リリースの手順

1. `v1.2.3` の形のタグを push する。CI が下書きのリリースを作る。
2. 下書きの `SHA256SUMS` を、秘密鍵のある PC に取得する。
3. `go run ./scripts/signtool sign <秘密鍵> SHA256SUMS`
4. できた `SHA256SUMS.sig` を下書きに追加する。
5. zip とインストーラーを確かめて公開する。

公開した後にファイルを差し替える場合は、`SHA256SUMS` を作り直して署名し直します。
署名が無いリリースは、利用者の Orca Port では入れられません(案内だけ出ます)。

## 更新の署名鍵(Ed25519)

鍵は一度だけ、手元の PC で作ります。

```powershell
go run ./scripts/signtool keygen <USBメモリなどの保存先>\orcaport-update.key
```

- 表示される公開鍵を、GitHub のリポジトリ変数 `ORCAPORT_UPDATE_PUBKEY`
  (Settings → Secrets and variables → Actions → Variables)に設定する。
  手元でビルドする場合は同じ名前の環境変数か `-UpdatePublicKey` で渡す。
- 秘密鍵はリポジトリ、CI の secrets、クラウド同期フォルダに置かない。
  普段は外しておく媒体に保管し、別の場所に予備を1つ持つ。
- 公開鍵が未設定のビルドは、更新の確認と配布ページの案内だけを行う。
- 秘密鍵をなくすか漏らした場合は、新しい鍵のビルドをインストーラーで入れ直してもらう必要がある
  (古い版は古い鍵しか信用しない)。

## 図柄の差し替え

`cmd/orcaport-tray/icons/` の PNG を置き換えてビルドし直します。

| ファイル | 使う所 |
|---|---|
| `app.png` | 実行ファイルとインストーラー(`web/icon-512.png` の写し) |
| `tray-on-dark.png` | 暗いタスクバーの通知領域 |
| `tray-on-light.png` | 明るいタスクバーの通知領域 |

いずれも正方形で、256px 以上。

## llama.cpp の版を上げる

`internal/engineget/pins.go` の版、大きさ、SHA-256 を、GitHub のリリース API の値に合わせます。

## 署名していないことについて

実行ファイルとインストーラーにはコード署名がありません。SmartScreen の警告が出るので、
配布ページにも `installer/notice-ja.txt` と同じ案内を書いてください。
