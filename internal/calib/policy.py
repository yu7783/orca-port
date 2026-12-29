"""3つの規則(fifo / priority / orca)を、同じ仕事で実機比較する。

python policy.py <orcaport.exe> <設定ファイル> <出力.json> [場面,...] [繰り返し数]

優先度は指定しない。アプリから見える違いは、チャットが逐次表示で、一括処理がそうでないことだけ。
規則ごとに本体を起動し直し、モデルを読み込んでから測る。順番の影響を減らすため、回ごとに規則の順を変える。
"""
import json, os, random, statistics, subprocess, sys, threading, time, urllib.request

from lib import Watch, wait_quiet

BASE = "http://127.0.0.1:18100"
WORDS = "会議 予算 日程 担当 資料 確認 変更 提案 顧客 品質 検査 出荷 倉庫 契約 見積 報告 課題 対応 期限 部品".split()


def text(rng, n):
    return "、".join(f"{rng.choice(WORDS)}{rng.randrange(1000)}" for _ in range(n))


# (到着秒, 種類, アプリ, 束, 入力の語数, 出力トークン数)
def scenario(name, seed):
    rng = random.Random(seed)
    jobs = []
    if name == "batch-chat":  # 要約24件の最中に、短いチャットが5回
        jobs += [(0, "batch", "minutes", "summary", 110, 100)] * 24
        jobs += [(6 + 11 * i + rng.random() * 4, "chat", "talk", "", 12, 60) for i in range(5)]
    elif name == "multi-batch":  # 2つのアプリの一括処理が重なり、短いチャットが5回
        jobs += [(0, "batch", "minutes", "summary", 110, 100)] * 13
        jobs += [(2, "batch", "novel", "proofread", 60, 160)] * 10
        jobs += [(6 + 11 * i + rng.random() * 4, "chat", "talk", "", 12, 60) for i in range(5)]
    else:
        raise SystemExit("場面がありません: " + name)
    return [(*j, text(rng, j[4])) for j in jobs]


def run_job(t0, j, out):
    at, kind, app, bundle, _, n, words = j
    time.sleep(max(0, t0 + at - time.time()))
    chat = kind == "chat"
    body = {"model": "gemma4", "stream": chat, "max_tokens": n, "ignore_eos": True, "temperature": 0,
            "chat_template_kwargs": {"enable_thinking": False},
            "messages": [{"role": "user", "content": words + ("\nこれについて一言ください。" if chat else "\n以上を要約してください。")}]}
    h = {"Content-Type": "application/json", "X-Orca-App": app}
    if bundle:
        h["X-Orca-Bundle"] = bundle
    r = {"kind": kind, "app": app, "at": round(at, 1)}
    start = time.time()
    try:
        with urllib.request.urlopen(urllib.request.Request(BASE + "/v1/chat/completions", json.dumps(body).encode(), h), timeout=600) as res:
            for line in res:
                if chat and "first" not in r and line.startswith(b"data: {"):
                    d = json.loads(line[6:]).get("choices") or [{}]
                    if (d[0].get("delta") or {}).get("content"):
                        r["first"] = round(time.time() - start, 2)
    except Exception as e:
        r["error"] = f"{type(e).__name__}: {e}"
    r["done"], r["end"] = round(time.time() - start, 2), round(time.time() - t0, 2)
    out.append(r)


def get(path):
    with urllib.request.urlopen(BASE + path, timeout=5) as r:
        return json.load(r)


def measure(exe, cfg, policy, name, seed):
    wait_quiet(time.time() + 60)
    p = subprocess.Popen([exe, "-config", cfg, "serve", "-policy", policy], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        for _ in range(100):
            try:
                get("/orca/v1/info")
                break
            except Exception:
                if p.poll() is not None:
                    raise SystemExit("起動できません")
                time.sleep(0.2)
        warm = []
        run_job(time.time(), (0, "batch", "warmup", "", 5, 5, "準備"), warm)
        if "error" in warm[0]:
            raise SystemExit("読み込みに失敗: " + warm[0]["error"])
        out, watch, t0 = [], Watch(), time.time()
        ts = [threading.Thread(target=run_job, args=(t0, j, out)) for j in scenario(name, seed)]
        [t.start() for t in ts]
        [t.join() for t in ts]
        others = watch.mean()
    finally:
        p.terminate()
        p.wait(20)
    chats = sorted((r for r in out if r["kind"] == "chat"), key=lambda r: r["at"])
    return {"policy": policy, "scenario": name, "seed": seed, "otherGPU": others,
            "first": [r.get("first") for r in chats], "done": [r["done"] for r in chats],
            "batchEnd": max(r["end"] for r in out if r["kind"] == "batch"), "errors": [r["error"] for r in out if "error" in r]}


QUIET = 15  # 他のアプリのGPU使用率(平均%)がこれを超えた回は、規則によらず集計に入れない


def quiet(r):
    return r["otherGPU"] <= QUIET


if __name__ == "__main__":
    exe, cfg, dst = map(os.path.abspath, sys.argv[1:4])
    names = (sys.argv[4] if len(sys.argv) > 4 else "batch-chat,multi-batch").split(",")
    reps = int(sys.argv[5]) if len(sys.argv) > 5 else 3
    order = ["fifo", "priority", "orca"]
    # 続きから。外した回も残し、足りない組み合わせだけを測る
    rows = json.load(open(dst, encoding="utf-8")) if os.path.exists(dst) else []
    for attempt in range(3):
        for rep in range(reps):
            for name in names:
                for policy in order[rep % 3:] + order[:rep % 3]:
                    if any(quiet(r) and (r["scenario"], r["policy"], r["seed"]) == (name, policy, rep + 1) for r in rows):
                        continue
                    rows.append(measure(exe, cfg, policy, name, rep + 1))
                    print(json.dumps(rows[-1], ensure_ascii=False), flush=True)
                    json.dump(rows, open(dst, "w", encoding="utf-8"), ensure_ascii=False, indent=1)
                    time.sleep(3)
    print(f"集計から外した回: {sum(not quiet(r) for r in rows)} / {len(rows)}")
    for name in names:
        for policy in order:
            r = [x for x in rows if x["scenario"] == name and x["policy"] == policy and quiet(x)]
            if not r:
                continue
            first, done = [v for x in r for v in x["first"] if v], [v for x in r for v in x["done"]]
            print(f"{name:12} {policy:9} {len(r)}回 1文字目 中央{statistics.median(first):6.1f}秒 最大{max(first):6.1f}秒  "
                  f"完了 中央{statistics.median(done):6.1f}秒 最大{max(done):6.1f}秒  全体{statistics.mean(x['batchEnd'] for x in r):6.1f}秒  失敗{sum(len(x['errors']) for x in r)}")
