# 管理APIの拡張（18100の画面用）

既存の `/admin/api/state`・`/events`・`/bundles`・`/jobs`・`/pause` に加える。
「端末」列が `可` のものだけ、スマホの入口（18101）からも使える。他はこのPCの画面だけ。

## 状態（`/admin/api/state` と SSE に追加する項目。無い機能は `null`）

```json
{
  "gate": {"local": false, "background": false, "detail": "", "reasons": [{"code": "game|temperature|schedule|manual", "detail": "日本語", "vars": {}}]},
  "setup": {"engineFound": true, "missingModels": [], "firstRun": false, "needsRestart": false},
  "modelErrors": {"モデル名": "符号"},
  "cost": {"month": "2026-12", "spent": 1.23, "limit": 10, "currency": "USD", "unknown": 0},
  "features": {"cloud": true, "remote": false, "rpac": true, "gameMode": true, "store": "persistent", "problems": ["日本語"], "issues": [{"code": "secrets|store|prices|ledger|auth|push|settings|phone", "detail": "日本語"}]},
  "viewer": {"role": "admin", "device": ""}
}
```

`viewer.role` は `admin`（このPC）・`queue`・`view`。画面は権限のない操作を出さない。
仕事には `where`: `local` / `cloud`、束には `whereReason`（日本語1行、無ければ空）と `whereReasonCode`（`local` / `cloud` / `trial`）を加える。
`gate.reasons` の `manual` は利用者の一時停止（`local`・`background` は立たない）。`vars` は訳した文に差し込む値。

### 符号と言語

文は日本語で返し、機械用の符号を添える。画面は日本語以外では符号から訳し、訳が無い符号は文をそのまま出す。
エラーの符号は `errorCode`（モデル一覧）、`modelErrors`（状態）、`errCode`（履歴）:
`engine_missing`・`model_missing`・`load_failed`・`crashed`・`cooldown`・`unknown_model`・`cancelled`・`closed`。

## 履歴

| 方法 | 経路 | 端末 |
|---|---|---|
| GET | `/admin/api/history?limit=50&before=<時刻>` | 可 |
| GET | `/admin/api/usage?days=30` | 可 |

履歴は `core.Record` と `where`・`cost`（不明は `null`）。本文は返さない。
`usage` は日別・アプリ別・モデル別の件数、トークン数、費用、チャットの待ち時間（中央値と95%値）。

## 設定

| 方法 | 経路 | 内容 |
|---|---|---|
| GET | `/admin/api/settings` | 現在値と、再起動が要る項目名の一覧。鍵は含めない |
| PATCH | `/admin/api/settings` | 送った項目だけ変更。不正なら400で項目ごとの理由。`version` 不一致は409 |

```json
{
  "version": 3,
  "gameMode": {"enabled": true, "apps": ["game.exe"], "graceSeconds": 30},
  "schedule": {"enabled": false, "background": [{"days": [1,2,3,4,5], "from": "23:00", "to": "07:00"}]},
  "thermal": {"enabled": true, "stopC": 83, "resumeC": 75},
  "keepAwake": false,
  "idleUnloadMinutes": 5,
  "cloud": {"enabled": false, "policy": "saving|fast|quality", "monthlyLimit": 10, "currency": "USD", "batchDiscount": false},
  "apps": [{"app": "orca-novel", "class": "auto|background|normal|interactive", "allowExternal": false, "allowAutoRoute": false, "rpac": false, "monthlyLimit": null}],
  "aliases": {"smart": "main"},
  "defaultModel": "main",
  "remote": {"enabled": false}
}
```

- `gameMode.suggestion`（読み取り専用）: 全画面で動いているアプリ名の候補
- `apps` には、これまでに接続のあったアプリも既定値で並べる

## モデル

| 方法 | 経路 | 内容 |
|---|---|---|
| GET | `/admin/api/models` | 一覧。種類（ローカル・クラウド）、状態、VRAM、文脈長、直近のエラー、別名 |
| POST | `/admin/api/models/{name}/load` `/unload` | 使用中の解放は409 |

## クラウド

| 方法 | 経路 | 内容 |
|---|---|---|
| GET | `/admin/api/cloud/providers` | 接続先、鍵の有無と末尾4桁、対応モデルと価格（不明は `null`） |
| POST | `/admin/api/compare` | `{"bundleId","cloudModel","samples":3}` お試し比較の見積もりを作る。まだ送信しない |
| POST | `/admin/api/compare/{id}/approve` | 費用と外部送信を承認して実行 |
| GET | `/admin/api/compare/{id}` | 進み具合と結果。結果の本文を返すのはこの経路だけで、このPCの画面に限る |
| POST | `/admin/api/compare/{id}/choose` | `{"where":"local"\|"cloud"}` 残り全部に適用 |

鍵の登録は画面で行わない。画面には `orcaport key set <接続先>` の案内だけを出す。

## 端末と通知

端末の登録・承認・一覧・失効は `/auth/`、通知は `/push/`。形式は `internal/auth`、`internal/push` の実装に従う。
端末の権限を変える API は無い。失効させて、登録し直す。

| 方法 | 経路 | 内容 |
|---|---|---|
| GET | `/admin/api/remote/status` | Tailscaleの導入・ログイン状況、HTTPS名、実行すべきコマンド（表示のみ） |

## 初回の準備（このPCだけ。スマホの入口の許可一覧に入れない）

| 方法 | 経路 | 内容 |
|---|---|---|
| GET | `/admin/api/setup` | llama-server の状態、導入の進み具合、登録したモデル、`needsRestart`、再起動の待ち |
| GET | `/admin/api/setup/engine/plan?kind=` | 取得するファイル名・出所・大きさ・ライセンスと、内容を表す `id`。まだ通信しない |
| POST | `/admin/api/setup/engine/install` | `{"planId","kind"}`。確認した内容と違えば409 `plan_changed` |
| POST | `/admin/api/setup/engine/cancel` | 取得をやめる。今の版は変わらない |
| POST | `/admin/api/setup/models/inspect` | `{"path"}`。GGUF を確かめ、名前・文脈長・層数と初期値の提案を返す |
| POST | `/admin/api/setup/models` | `{"path","name","ctxSize","gpuLayers","slots"}` で登録 |
| POST | `/admin/api/setup/models/{name}/remove` | 登録だけ外す。ファイルは消さない。依頼が残っていれば409 |
| POST | `/admin/api/restart` | `{"cancel":false}`。応答を待つ依頼が終わってから本体の中で起動し直す |

- `serverPath`・`extraArgs` など実行につながる値は受け取らない（不明な項目は400）。CLI と `config.json` だけで変える。
- パスはドライブから始まる絶対パスで、拡張子 `.gguf`、先頭が `GGUF` の通常のファイル。`\\` で始まるネットワークの場所は断る。
- 再起動を待つ間、新しい生成の依頼とGPUの貸し出しは503（`restarting`）。受付番号の仕事は保存できる環境なら引き継ぐ。
- `config.json` が無い・モデルが空でも起動する。内容が壊れている場合は理由を出して止まり、作り直さない。
- 能力（`tools` など）は GGUF のテンプレートから分かる範囲と `--mmproj` の有無。`config.json` の `capabilities`（`{"モデル名":["tools"]}`）で指定できる。クラウドはこの指定だけ。分からないものは「無い」とする。
- 追加の符号: `path_invalid`・`path_relative`・`path_network`・`path_missing`・`not_gguf`・`gguf_broken`・`name_invalid`・`name_taken`・`value_invalid`・`plan_changed`・`installing`・`unsupported`・`config_invalid`。

## エラーの形

`/admin/api/`・`/auth/`・`/push/` は `{"error":{"code":"...","message":"日本語","fields":{"項目":"理由"}}}`（`fields` は設定の検証だけ）。
符号: `invalid`・`unauthorized`・`forbidden`・`not_found`・`conflict`・`too_large`・`unsupported_media_type`・`rate_limited`・`unavailable`・`internal`、
個別に `model_busy`・`no_room`・`budget_exceeded`・`no_samples`・`external_not_allowed`・`cloud_disabled`。
互換API（`/v1/` など）と `/orca/` は各APIの形式。

## 実装の補足

- 画面が裏に回っている間は `/admin/api/events?gpu=0` で接続し、GPUの取得を止める。
- `restartRequired` には `cloud.currency` が入る。別名と既定モデルは再起動なしで反映する。
- 一括処理（割引）の仕事は本体の順番待ちを通らないため、履歴に残らない。
- お試し比較の試す件数は5件まで。
- スマホの入口（閲覧の権限以上）で使える追加の経路は `history` と `usage` だけ。

## アプリの鍵(このPC専用)

- `GET /auth/admin/apps` → `[{"id","active"}]`。鍵を発行したことのあるアプリ
- `POST /auth/admin/apps/{id}/key` `{}` → `{"key"}`。発行し直すと前の鍵は無効。応答は保存しない
- `POST /auth/admin/apps/{id}/revoke` `{}`

外部送信の許可は、鍵を発行済みで有効な名前だけに効く。鍵なしで名乗った依頼の名前には ` (鍵なし)` が付く。
