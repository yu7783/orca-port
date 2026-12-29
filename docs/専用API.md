# Orcaシリーズ専用API（v1）

互換API（OpenAI / Ollama形式）では表せない情報をやり取りする。既存のアプリは互換APIのまま動き、専用APIへの対応は任意とする。

## 段階0で作るもの

### 1. 互換APIへの追加ヘッダー

既存の接続コードを残したまま、ヘッダーを足すだけで使える。日本語はパーセントエンコード（UTF-8）で送る。

| ヘッダー | 内容 | 例 |
|---|---|---|
| `X-Orca-App` | アプリ名 | `orca-novel` |
| `X-Orca-Key` | アプリの鍵。クラウドを使うアプリだけ。`Authorization: Bearer` でもよい。鍵があれば `X-Orca-App` より鍵のアプリ名を使う | （発行した鍵） |
| `X-Orca-Bundle` | 束を識別するID | `chapter3-summary` |
| `X-Orca-Bundle-Label` | 画面に出す名前 | `第3章の要約` |
| `X-Orca-Bundle-Total` | 全件数 | `120` |
| `X-Orca-Priority` | `background` `normal` `interactive` | `background` |
| `X-Orca-Context-Managed` | `1`なら、アプリが文脈の長さを管理している。会話の圧縮も、お試し比較のための本文の控えもしない。`features`に`context-managed`がある版で使える | `1` |

- `urgent`は受け付けず、400を返す。最優先は利用者だけが付けられる
- `high`は`interactive`、`low`は`background`の別名として受け付ける
- 解釈できない値は400を返す。黙って無視しない

### Orca Portの見分け方

`GET /orca/v1/info`は`{"name":"orcaport","version":"…","apiVersion":1,"features":["jobs", …]}`を返す。自作アプリはこれで接続先を確かめ、`features`にある機能だけを使う。`GET /v1/models`の`owned_by`は`orcaport`。

### 2. 受付番号方式

| メソッド | パス | 動作 |
|---|---|---|
| POST | `/orca/v1/jobs` | 受け付けて202と`{"id","bundleId","state","persistent"}`を返す |
| GET | `/orca/v1/jobs/{id}` | 状態、待っている理由、出力トークン数 |
| GET | `/orca/v1/jobs/{id}/result` | 完了なら結果、未完了なら409、失敗なら理由付きの502 |
| DELETE | `/orca/v1/jobs/{id}` | 取り消す |
| POST | `/orca/v1/jobs/{id}/retry` | 失敗した仕事を同じ受付番号でやり直す。失敗以外は409 |
| GET | `/orca/v1/bundles/{id}` | 束の件数、残り、完了予定 |

POSTの本文：

```json
{
  "app": "orca-novel",
  "bundle": {"id": "chapter3-summary", "label": "第3章の要約", "total": 120},
  "priority": "background",
  "idempotencyKey": "chapter3-scene12",
  "request": { "model": "...", "messages": [] }
}
```

`request`はOpenAIの`/v1/chat/completions`と同じ形で、結果も同じ形で返す。`stream`は無視せず、`true`なら400を返す。

**受付**：202を返すのは保存できた後だけ。保存できなければ受け付けず、理由付きの503を返す。`persistent`が`true`なら、本体の再起動や電源断の後も残る。`false`（暗号化保存が使えない環境）ではメモリにだけ置く。受付後は、接続を切っても仕事は続く。

**二重投入の防止**：`idempotencyKey`（任意、256バイト以内）を付けると、同じアプリの同じキーでは新しい仕事を作らず、既存の受付番号を返す。`request`の内容が違えば409。キーは仕事の保持期間だけ覚える。

**再起動**：待機中と実行途中だった仕事は、受付順に、優先度・束・保留・手動の順番を戻して積み直す。実行は「最低1回」で、完了を保存する前に停止すると、同じ仕事がもう一度実行される。実行途中の異常停止が3回続いた仕事は失敗にする。本体を終了しただけでは取り消しにならない。`bundleId`は再起動後も変わらない。

**保持と制限**：
- 保存する場合、終了した仕事と結果は24時間、本文と結果の合計1GiBまで。超えると古い終了済みから消す。本文は暗号化する
- 保存しない場合は、完了から1時間、合計200件まで
- 再起動後、`outputTokens`と`restarts`は0に戻る

## GPUの順番待ち

画像の拡大処理など、LLM以外でGPUを使うアプリが同じ順番待ちに参加する仕組み。許可が出た時点で、Orca Portが起動した llama-server はすべて止まっている。許可中はLLMを読み込まない。

| メソッド | パス | 動作 |
|---|---|---|
| POST | `/orca/v1/gpu-leases` | 申し込む。202と`{"id","state":"waiting"}` |
| GET | `/orca/v1/gpu-leases/{id}?wait=30` | 状態を返す。待機中なら変わるまで最大30秒待つ |
| POST | `/orca/v1/gpu-leases/{id}/heartbeat` | 期限を延ばす。`{"done":12}`で完了件数を報告できる（任意） |
| DELETE | `/orca/v1/gpu-leases/{id}` | 返却する。待機中なら申し込みの取り下げ |

POSTの本文（`app`以外は省略できる）：

```json
{
  "app": "my-upscaler",
  "label": "写真の拡大",
  "priority": "background",
  "ttlSeconds": 30,
  "bundle": {"id": "album-1", "label": "旅行の写真", "total": 40}
}
```

状態は`waiting`（`reason`に理由）、`granted`、`released`、`expired`。`priority`は`background` `normal` `interactive`。

使う側の約束：

1. 申し込み、`granted`になるまで`GET ?wait=30`を繰り返す。`granted`になる前にGPUを使わない
2. 使っている間は、`ttlSeconds`（既定30、5〜300）より短い間隔で`heartbeat`を送る。途絶えると自動で返却し、次の仕事が始まる
3. 終わったら`DELETE`する
4. `heartbeat`が410を返したら、GPUの利用を止めて`DELETE`する。利用者が取り消した場合は、返却か期限切れまで次の仕事を始めない

**制限**

- 許可した後は割り込まない。長い動画の処理などは、途中でチャットに順番を譲れない。譲りたい場合は、処理を短い単位に分けて、単位ごとに申し込む
- Orca Port を通さないGPUの利用は分からない
- 再起動すると申し込みは消える。404が返ったら申し込み直す

## 段階1以降

- 期限の指定（「朝7時までに」）。守る仕組みができるまで、受け口も作らない
- 実行先の希望（ローカル限定、クラウド可）
- 完了の通知
- 自作アプリの対応。既存アプリの変更は、段階0の結果を見て決める
