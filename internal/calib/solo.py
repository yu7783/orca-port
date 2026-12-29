"""測定2: 単独の入力処理・生成速度と、思考の有無。"""
from lib import *

res = {}


def run(s, label, n, reps=3, gen=128):
    rows = []
    for _ in range(reps):
        x = Stream(s, "/completion", {"prompt": prompt_tokens(s, n), "n_predict": gen,
                                      "ignore_eos": True, "cache_prompt": False}).go().wait()
        t = x.timings
        rows.append({"ttft": x.ttft(), "prefill_tps": t["prompt_per_second"], "gen_tps": t["predicted_per_second"]})
    res[label] = rows
    print(f"{label}: ttft_s {med([r['ttft'] for r in rows])} prefill_tps {med([r['prefill_tps'] for r in rows])} "
          f"gen_tps {med([r['gen_tps'] for r in rows])}", flush=True)


with Server(99, 2, 16384, name="solo") as s:
    for n in (200, 1500, 4000):
        run(s, f"ngl99_in{n}", n)
    for think in (True, False):
        rows = []
        for i in range(3):
            q = f"{17 + i}個のりんごを3人に同じ数ずつ配ると余りはいくつか。よく考えてから答えてください。"
            x = Stream(s, "/v1/chat/completions", {"messages": [{"role": "user", "content": q}], "max_tokens": 300,
                       "cache_prompt": False, "chat_template_kwargs": {"enable_thinking": think}}).go().wait()
            rows.append({"think": x.ttft("think"), "text": x.ttft("text"), "nthink": len(x.text("think")),
                         "head": x.text()[:60]})
        res[f"think_{think}"] = rows
        print(f"enable_thinking={think}: first_think_s {med([r['think'] for r in rows])} "
              f"first_text_s {med([r['text'] for r in rows])} think_chars {[r['nthink'] for r in rows]} {rows[0]['head']!r}")
    print("gpu", gpu())
with Server(32, 2, 16384, name="solo32") as s:
    run(s, "ngl32_in1500", 1500)
save("solo", res)
