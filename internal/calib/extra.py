"""思考ありの最初の1文字(思考/本文)と、/completion の本文に思考タグが残るか。引数: think または ngl(層数)。"""
import sys
from lib import *

if sys.argv[1] == "think":
    with Server(99, 2, 16384, name="think") as s:
        rows = []
        for i in range(3):
            q = f"{17 + i}個のりんごを3人に同じ数ずつ配ると余りはいくつか。よく考えてから答えてください。"
            w = Watch()
            x = Stream(s, "/v1/chat/completions", {"messages": [{"role": "user", "content": q}],
                       "max_tokens": 1500, "cache_prompt": False}).go().wait()
            rows.append({"think": x.ttft("think"), "text": x.ttft("text"), "ext": w.mean()})
            print(f"  rep {rows[-1]}", flush=True)
        print(f"think: first_think_s {med([r['think'] for r in rows])} first_text_s {med([r['text'] for r in rows])} ext {med([r['ext'] for r in rows])}")
        tp = s.post("/apply-template", {"messages": [{"role": "user", "content": q}]})["prompt"]
        r = s.post("/completion", {"prompt": tp, "n_predict": 40, "temperature": 0, "return_tokens": True})
        again = s.tokenize(r["content"], special=True)
        print("completion content head:", repr(r["content"][:100]), "| 文字列から戻したトークン列が一致:", again == r["tokens"])
        save("think", rows)
else:
    ngl = int(sys.argv[1])
    with Server(ngl, 1, 8192, name=f"ngl{ngl}") as s:
        rows = []
        for _ in range(3):
            w = Watch()
            x = Stream(s, "/completion", {"prompt": prompt_tokens(s, 200), "n_predict": 24, "ignore_eos": True,
                                          "cache_prompt": False}).go().wait()
            rows.append({"prefill": x.timings["prompt_per_second"], "gen": x.timings["predicted_per_second"], "ext": w.mean()})
            print(f"  rep {rows[-1]}", flush=True)
        print(f"ngl{ngl}: prefill {med([r['prefill'] for r in rows])} gen {med([r['gen'] for r in rows])} ext {med([r['ext'] for r in rows])} "
              f"cpu_load {subprocess.check_output(['powershell', '-NoProfile', '-Command', '(Get-CimInstance Win32_Processor).LoadPercentage'], text=True).strip()}")
        save(f"ngl{ngl}", rows)
