"""測定6: /apply-template + /completion で途中から再開。温度0・同じ種。"""
import time
from lib import *

QS = ["海辺の町の朝を描いた短い物語を書いてください。",
      "家庭でできる観葉植物の世話の基本を順番に説明してください。",
      "雨の日の過ごし方の提案を十個、理由を添えて挙げてください。",
      "自転車の仕組みを小学生にもわかるように説明してください。",
      "架空の博物館の案内文を丁寧な口調で書いてください。"]
N, CUT = 200, 80
res = []
with Server(99, 1, 8192, name="resume") as s:
    for i, q in enumerate(QS):
        tp = s.post("/apply-template", {"messages": [{"role": "user", "content": q}]})["prompt"]
        ids = s.tokenize(tp, special=True)
        if ids[0] != 2:
            ids = [2] + ids
        base = {"temperature": 0, "seed": 1, "return_tokens": True, "ignore_eos": False}

        def run(prompt, n, cache):
            return Stream(s, "/completion", dict(base, prompt=prompt, n_predict=n, cache_prompt=cache)).go().wait()

        e0 = ext_gpu()
        full = run(ids, N, False)
        again = run(ids, N, False)
        part = run(ids, CUT, False)
        row = {"q": q, "full_tokens": len(full.tokens), "deterministic": full.tokens == again.tokens,
               "full_ttft": full.ttft()}

        def check(label, prompt, cache):
            r = run(prompt, N - len(part.tokens), cache)
            out = part.tokens + r.tokens
            first_diff = next((k for k, (a, b) in enumerate(zip(out, full.tokens)) if a != b), None)
            row[label] = {"ttft": r.ttft(), "cache_n": r.timings.get("cache_n"), "prompt_n": r.timings.get("prompt_n"),
                          "match": out == full.tokens, "first_diff": first_diff,
                          "text_match": part.text() + r.text() == full.text()}

        # 直後(同じ枠に残っている)
        run(ids, CUT, True)
        check("ids_warm", ids + part.tokens, True)
        # 別の仕事を挟む
        run(ids, CUT, True)
        s.post("/completion", {"prompt": prompt_tokens(s, 1000), "n_predict": 16})
        check("ids_after_other", ids + part.tokens, True)
        check("ids_nocache", ids + part.tokens, False)
        check("string_nocache", tp + part.text(), False)
        time.sleep(1.5)
        row["ext_gpu_pct"] = [e0[0], ext_gpu()[0]]
        res.append(row)
        print(f"ex{i}: ext {row['ext_gpu_pct']} tokens {row['full_tokens']} deterministic {row['deterministic']} full_ttft {row['full_ttft']:.2f} | "
              + " | ".join(f"{k}: match {v['match']} text {v['text_match']} diff@{v['first_diff']} "
                           f"ttft {v['ttft']:.2f} cache {v['cache_n']} new {v['prompt_n']}"
                           for k, v in row.items() if isinstance(v, dict)), flush=True)
save("resume", res)
