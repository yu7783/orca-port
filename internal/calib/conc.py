"""測定3: 2件同時の生成と、生成中に入力が来たときの停止時間。

引数: ラベル 条件 [追加の引数...]   条件は pair、solo入力長(例 solo1500)、または後から来る入力のトークン数。
他プロセスのGPU使用が混ざった回は印を付け、きれいな回が3つ集まるか90秒たつまで繰り返す。
"""
import sys, time
from lib import *

label, cond, extra = sys.argv[1], sys.argv[2], tuple(sys.argv[3:])
LIMIT = 15  # 他プロセスの平均使用率(%)がこれ以下の回を採用


def gen_body(s, n, out):
    return {"prompt": prompt_tokens(s, n), "n_predict": out, "ignore_eos": True, "cache_prompt": False}


def rate(x, a, b):
    """区間 (a, b] に届いた片の数/秒。"""
    return sum(1 for t, _, _ in x.events if a < t <= b) / (b - a)


def pair(s):
    w = Watch()
    b1, b2 = gen_body(s, 200, 200), gen_body(s, 200, 200)
    x, y = Stream(s, "/completion", b1).go(), Stream(s, "/completion", b2).go()
    x.wait(), y.wait()
    ext = w.mean()
    a = max(x.events[0][0], y.events[0][0])
    b = min(x.events[-1][0], y.events[-1][0])
    return {"each_a": rate(x, a, b), "each_b": rate(y, a, b), "total": rate(x, a, b) + rate(y, a, b), "ext": ext}


def arrive(s, n):
    ab, bb = gen_body(s, 200, 3000), gen_body(s, n, 48)
    w = Watch()
    a = Stream(s, "/completion", ab).go()
    while len(a.events) < 50:
        time.sleep(0.05)
    b = Stream(s, "/completion", bb).go()
    b.wait()
    ext = w.mean()
    a.cancel()
    a.join(30)
    ts = [t for t, _, _ in a.events]
    first, last = b.events[0][0], b.events[-1][0]
    gaps = [q - p for p, q in zip(ts, ts[1:]) if b.t0 < q and p < first]
    prior = [t for t in ts if t <= b.t0]
    return {"base_tps": (len(prior) - 1) / (prior[-1] - prior[0]), "b_ttft": b.ttft(),
            "a_tps_during_b_input": rate(a, b.t0, first), "a_max_gap": max(gaps) if gaps else first - b.t0,
            "a_tokens_during_b_input": sum(1 for t in ts if b.t0 < t <= first),
            "a_tps_both_gen": rate(a, first, last), "b_prefill_tps": b.timings["prompt_per_second"], "ext": ext}


def solo(s, n):
    w = Watch()
    x = Stream(s, "/completion", gen_body(s, n, 200)).go().wait()
    ext = w.mean()
    return {"ttft": x.ttft(), "prefill_tps": x.timings["prompt_per_second"],
            "gen_tps": x.timings["predicted_per_second"], "ext": ext}


deadline = time.time() + 90
rows = []
with Server(99, 2, 16384, extra, name=f"c_{label}_{cond}") as s:
    while sum(r["ext"] <= LIMIT for r in rows) < 3 and wait_quiet(deadline):
        r = pair(s) if cond == "pair" else solo(s, int(cond[4:])) if cond.startswith("solo") else arrive(s, int(cond))
        rows.append(r)
        print("  rep " + " ".join(f"{k}={v:.3g}" for k, v in r.items()), flush=True)
        time.sleep(0.5)
clean = [r for r in rows if r["ext"] <= LIMIT]
print(f"{label} {cond}: clean {len(clean)}/{len(rows)}: " + " | ".join(f"{k} {med([r[k] for r in clean])}" for k in (clean or [{}])[0]), flush=True)
old = []
p = os.path.join(OUT, f"c_{label}_{cond}.json")
if os.path.exists(p):
    old = json.load(open(p, encoding="utf-8"))
save(f"c_{label}_{cond}", old + rows)
