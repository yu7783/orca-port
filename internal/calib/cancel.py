"""測定4: 接続を切ってから枠が空くまで。"""
import json, threading, time, http.client
from lib import *


def busy(s):
    _, d = s.req("GET", "/slots")
    return [x["is_processing"] for x in d]


def wait_free(s, t0, want):
    while sum(busy(s)) > want:
        time.sleep(0.02)
        if time.perf_counter() - t0 > 120:
            break
    return time.perf_counter() - t0


res = {}
with Server(99, 2, 16384, name="cancel") as s:
    for label, n, delay, other in [("gen", 200, None, False), ("gen_with_other", 200, None, True),
                                   ("prefill4000", 4000, 1.0, False), ("nonstream", 200, 3.0, False)]:
        rows = []
        for _ in range(3):
            body = {"prompt": prompt_tokens(s, n), "n_predict": 1500, "ignore_eos": True, "cache_prompt": False}
            o = None
            if other:
                o = Stream(s, "/completion", dict(body, prompt=prompt_tokens(s, 200))).go()
                while not o.events:
                    time.sleep(0.05)
            if label == "nonstream":
                c = http.client.HTTPConnection(HOST, s.port)
                c.request("POST", "/completion", json.dumps(body), {"Content-Type": "application/json"})
                time.sleep(delay)
                t0 = time.perf_counter()
                c.close()
            else:
                x = Stream(s, "/completion", body).go()
                if delay:
                    time.sleep(delay)
                else:
                    while len(x.events) < 40:
                        time.sleep(0.05)
                assert sum(busy(s)) >= 1
                t0 = time.perf_counter()
                x.cancel()
            sec = wait_free(s, t0, 1 if other else 0)
            rows.append(sec)
            if o:
                o.cancel()
                wait_free(s, time.perf_counter(), 0)
        res[label] = rows
        print(f"{label}: free_after_s {med(rows)}", flush=True)
save("cancel", res)
