"""測定5: 切ってから同じ仕事を最初からやり直すときの入力キャッシュ。"""
import time
from lib import *

res = {}
for np_, label0 in ((1, "np1"), (2, "np2")):
    with Server(99, np_, 8192 * np_, name=f"retry_{label0}") as s:
        for n in (1500, 4000) if np_ == 1 else (1500,):
            cases = [("immediate", 0, False), ("after_other", 1, False)]
            if n == 1500 and np_ == 1:
                cases += [("cut_in_prefill_after_other", 1, True), ("after_3_others", 3, False)]
            for label, others, early in cases:
                rows = []
                for _ in range(3):
                    body = {"prompt": prompt_tokens(s, n), "n_predict": 600, "ignore_eos": True}
                    x = Stream(s, "/completion", body).go()
                    if early:
                        time.sleep(n / 1000)  # 入力処理の途中(開始時の速度では半分前後)
                    else:
                        while len(x.events) < 30:
                            time.sleep(0.05)
                    x.cancel()
                    for _k in range(others):
                        s.post("/completion", {"prompt": prompt_tokens(s, 500), "n_predict": 16, "ignore_eos": True})
                    time.sleep(0.3)
                    y = Stream(s, "/completion", dict(body, n_predict=8)).go().wait()
                    rows.append({"ttft": y.ttft(), "cache_n": y.timings.get("cache_n"),
                                 "prompt_n": y.timings.get("prompt_n"), "first_events": len(x.events)})
                res[f"{label0}_{n}_{label}"] = rows
                print(f"{label0} in={n} {label}: ttft_s {med([r['ttft'] for r in rows])} "
                      f"cache_n {[r['cache_n'] for r in rows]} prompt_n {[r['prompt_n'] for r in rows]}", flush=True)
save("retry", res)
