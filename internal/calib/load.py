"""測定1: 読み込み時間と VRAM。"""
from lib import *

res = []
for name, ngl, np_, ctx, extra, reps in [
    ("np1_c8192", 99, 1, 8192, (), 3), ("np2_c16384", 99, 2, 16384, (), 3),
    ("np1_c4096", 99, 1, 4096, (), 3), ("np2_c8192", 99, 2, 8192, (), 3),
    ("np2_c8192_kvu", 99, 2, 8192, ("-kvu",), 1), ("ngl32_np1_c8192", 32, 1, 8192, (), 2)]:
    loads, vrams = [], []
    for i in range(reps):
        with Server(ngl, np_, ctx, extra, name=f"load_{name}") as s:
            for _ in range(np_):
                s.post("/completion", {"prompt": prompt_tokens(s, 1000), "n_predict": 8, "cache_prompt": False})
            used, free, temp = gpu()
            loads.append(s.load_s)
            vrams.append(used - s.before[0])
    print(f"== {name}: load_s {med(loads)} vram_MB {med(vrams)} free_last {free} temp {temp}", flush=True)
    res.append({"name": name, "load": loads, "vram": vrams})
save("load", res)
