"""起動確認: 層数、テンプレート、思考の有無、/slots。"""
import json, sys
from lib import *

with Server(ngl=int(sys.argv[1]), np=1, ctx=8192, name="probe") as s:
    print("load_s", round(s.load_s, 2), "vram", s.vram, "free", s.after[1])
    _, p = s.req("GET", "/props")
    print("slots", p.get("total_slots"), "caps", p.get("chat_template_caps"))
    print(p.get("chat_template", "")[-2500:])
    msg = [{"role": "user", "content": "短いあいさつを一文でください。"}]
    t = s.post("/apply-template", {"messages": msg})
    print("TEMPLATE", json.dumps(t, ensure_ascii=False))
    r = s.post("/v1/chat/completions", {"messages": msg, "max_tokens": 200})
    print(json.dumps(r, ensure_ascii=False)[:1500])
    r = s.post("/completion", {"prompt": prompt_tokens(s, 200), "n_predict": 64, "ignore_eos": True})
    print(r["timings"], r.get("tokens_evaluated"))
    print(gpu())
