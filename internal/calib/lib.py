"""llama-server 計測の共通部(Python 3.10、標準ライブラリのみ)。"""
import atexit, http.client, json, os, random, statistics, subprocess, sys, tempfile, threading, time

HOST = "127.0.0.1"
PORT = 18150
EXE = os.environ.get("CALIB_SERVER", "llama-server")  # llama-server の場所
MODEL = os.environ.get("CALIB_MODEL", "")  # GGUF の場所
OUT = os.environ.get("CALIB_OUT") or os.path.join(tempfile.gettempdir(), "orca-calib")
os.makedirs(OUT, exist_ok=True)


def gpu():
    """(使用MB, 空きMB, 温度)"""
    s = subprocess.check_output(["nvidia-smi", "--query-gpu=memory.used,memory.free,temperature.gpu",
                                 "--format=csv,noheader,nounits"], text=True)
    return tuple(int(float(x)) for x in s.strip().split(","))


def ext_gpu():
    """自分の llama-server 以外のGPU使用率(%)。仕事を流していない瞬間に呼ぶ。"""
    u = []
    for _ in range(3):
        u.append(int(subprocess.check_output(["nvidia-smi", "--query-gpu=utilization.gpu",
                                              "--format=csv,noheader,nounits"], text=True)))
        time.sleep(0.2)
    out = subprocess.check_output(["nvidia-smi", "pmon", "-c", "1", "-s", "u"], text=True)
    total, names = 0, []
    for line in out.splitlines():
        f = line.split()
        if len(f) > 4 and not line.startswith("#") and f[3].isdigit() and not f[-1].startswith("llama"):
            total += int(f[3])
            names.append(f"{f[-1]}={f[3]}")
    return statistics.median(u), names  # (全体の使用率の中央値, pmonの内訳(参考))


class Watch(threading.Thread):
    """計測中の他プロセスのGPU使用率を pmon で1秒ごとに記録する。mean() が混入の目安。"""

    def __init__(self):
        super().__init__(daemon=True)
        self.samples, self.done = [], False
        self.start()

    def run(self):
        while not self.done:
            out = subprocess.check_output(["nvidia-smi", "pmon", "-c", "1", "-s", "u"], text=True)
            self.samples.append(sum(int(f[3]) for f in map(str.split, out.splitlines())
                                    if len(f) > 4 and f[0] != "#" and f[3].isdigit()
                                    and not f[-1].startswith("llama")))
            time.sleep(0.5)

    def mean(self):
        self.done = True
        self.join(10)
        return round(statistics.mean(self.samples or [0]))


def wait_quiet(deadline, limit=20):
    """他の使用率が limit% 未満になるまで待つ。"""
    while time.time() < deadline:
        if ext_gpu()[0] < limit:
            return True
        time.sleep(1)
    return False


def check_gpu():
    used, free, temp = gpu()
    if temp > 85:
        raise SystemExit(f"中断: GPU温度 {temp}C")
    if free < 300:
        raise SystemExit(f"中断: VRAM空き {free}MB")
    return used, free, temp


def _bind_to_me(proc):
    """このPythonが強制終了されても子が残らないよう、ジョブオブジェクトに入れる。"""
    import ctypes
    from ctypes import wintypes as w
    k = ctypes.WinDLL("kernel32", use_last_error=True)
    k.CreateJobObjectW.restype = w.HANDLE
    k.SetInformationJobObject.argtypes = [w.HANDLE, ctypes.c_int, ctypes.c_void_p, w.DWORD]
    k.AssignProcessToJobObject.argtypes = [w.HANDLE, w.HANDLE]
    info = (ctypes.c_byte * 144)()  # JOBOBJECT_EXTENDED_LIMIT_INFORMATION(64bit)
    ctypes.c_uint32.from_buffer(info, 16).value = 0x2000  # KILL_ON_JOB_CLOSE
    job = k.CreateJobObjectW(None, None)
    if not (k.SetInformationJobObject(job, 9, info, len(info))
            and k.AssignProcessToJobObject(job, int(proc._handle))):
        proc.kill()
        raise OSError(ctypes.get_last_error(), "job object")
    _JOBS.append(job)


_JOBS = []


class Server:
    """自分が起動した llama-server だけを、保持した Popen(PID)で止める。"""

    def __init__(self, ngl=99, np=1, ctx=8192, extra=(), name="server", port=PORT):
        assert 18150 <= port <= 18159
        self.port = port
        self.log = os.path.join(OUT, name + ".log")
        self.args = [EXE, "-m", MODEL, "--host", HOST, "--port", str(port), "-ngl", str(ngl),
                     "-np", str(np), "-c", str(ctx), "-b", "512", "-ub", "256",
                     "-ctk", "q8_0", "-ctv", "q8_0", "-fa", "on", "-fit", "off", "-lv", "4", *extra]
        self.proc = None

    def __enter__(self):
        try:
            c = http.client.HTTPConnection(HOST, self.port, timeout=1)
            c.request("GET", "/health")
            c.getresponse()
            raise SystemExit(f"ポート {self.port} は使用中")
        except OSError:
            pass
        self.before = check_gpu()
        t0 = time.perf_counter()
        self.f = open(self.log, "w", encoding="utf-8")
        self.proc = subprocess.Popen(self.args, stdout=self.f, stderr=subprocess.STDOUT)
        atexit.register(self.stop)
        _bind_to_me(self.proc)
        print(f"# server pid={self.proc.pid} args={' '.join(self.args[3:])}", flush=True)
        while True:
            if self.proc.poll() is not None:
                raise RuntimeError("起動失敗: " + self.log)
            try:
                st, _ = self.req("GET", "/health", timeout=2)
                if st == 200:
                    break
            except OSError:
                pass
            if time.perf_counter() - t0 > 180:
                raise RuntimeError("起動が180秒を超えた")
            time.sleep(0.05)
        self.load_s = time.perf_counter() - t0
        self.after = gpu()
        self.vram = self.after[0] - self.before[0]
        self.stopping = False
        threading.Thread(target=self._watch, daemon=True).start()
        return self

    def _watch(self):
        while not self.stopping:
            try:
                check_gpu()
            except SystemExit as e:
                print(e, flush=True)
                self.stop()
                os._exit(3)
            except Exception:
                pass
            time.sleep(3)

    def stop(self):
        self.stopping = True
        p = self.proc
        if p and p.poll() is None:
            p.terminate()
            try:
                p.wait(20)
            except subprocess.TimeoutExpired:
                p.kill()
                p.wait(10)
            print(f"# stopped pid={p.pid}", flush=True)

    def __exit__(self, *a):
        self.stop()
        self.f.close()
        time.sleep(1.5)
        print(f"# vram used after stop={gpu()[0]}MB (before start {self.before[0]}MB)", flush=True)

    def req(self, method, path, body=None, timeout=600):
        c = http.client.HTTPConnection(HOST, self.port, timeout=timeout)
        c.request(method, path, None if body is None else json.dumps(body), {"Content-Type": "application/json"})
        r = c.getresponse()
        data = r.read().decode("utf-8")
        c.close()
        try:
            return r.status, json.loads(data)
        except ValueError:
            return r.status, data

    def post(self, path, body):
        st, d = self.req("POST", path, body)
        if st != 200:
            raise RuntimeError(f"{path} {st} {d}")
        return d

    def tokenize(self, text, special=False):
        return self.post("/tokenize", {"content": text, "add_special": special, "parse_special": special})["tokens"]


class Stream(threading.Thread):
    """SSE を読み、各片の時刻を記録する。cancel() は接続を切る。"""

    def __init__(self, srv, path, body):
        super().__init__(daemon=True)
        self.srv, self.path, self.body = srv, path, dict(body, stream=True)
        self.events = []  # (時刻, 種類 think/text, 文字列)
        self.timings, self.error, self.final = {}, None, {}
        self.cancelled = False
        self.tokens = []
        self.conn = None

    def go(self):
        self.t0 = time.perf_counter()
        self.start()
        return self

    def run(self):
        try:
            self.conn = c = http.client.HTTPConnection(HOST, self.srv.port, timeout=600)
            c.request("POST", self.path, json.dumps(self.body), {"Content-Type": "application/json"})
            self.sock = c.sock
            r = c.getresponse()
            if r.status != 200:
                self.error = f"{r.status} {r.read()!r}"
                return
            while True:
                line = r.readline()
                if not line:
                    break
                if not line.startswith(b"data: ") or line.startswith(b"data: [DONE]"):
                    continue
                t = time.perf_counter()
                d = json.loads(line[6:])
                if "choices" in d:
                    delta = d["choices"][0].get("delta", {}) if d["choices"] else {}
                    if delta.get("reasoning_content"):
                        self.events.append((t, "think", delta["reasoning_content"]))
                    if delta.get("content"):
                        self.events.append((t, "text", delta["content"]))
                elif d.get("content"):
                    self.events.append((t, "text", d["content"]))
                self.tokens += d.get("tokens") or []
                if d.get("timings"):
                    self.timings = d["timings"]
                if d.get("stop"):
                    self.final = d
        except Exception as e:
            if not self.cancelled:
                self.error = repr(e)
        finally:
            self.end = time.perf_counter()

    def cancel(self):
        import socket
        self.cancelled = True
        self.t_cancel = time.perf_counter()
        try:
            self.sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        try:
            self.sock.close()
        except OSError:
            pass

    def wait(self):
        self.join(600)
        if self.error:
            raise RuntimeError(self.error)
        return self

    def ttft(self, kind=None):
        for t, k, _ in self.events:
            if kind is None or k == kind:
                return t - self.t0
        return None

    def text(self, kind="text"):
        return "".join(s for _, k, s in self.events if k == kind)


_SUBJ = ["港の灯台守", "図書館の司書", "丘の上のパン屋", "朝市の花売り", "古い時計の修理工", "川沿いの郵便配達員",
         "山小屋の管理人", "町の測量士", "植物園の研究員", "路面電車の運転士"]
_ACT = ["は窓を開けて風の向きを確かめた", "は棚の帳面に今日の天気を書き足した", "は道具を丁寧に磨いて並べ直した",
        "は遠くの雲の形をしばらく眺めた", "は訪ねてきた子どもに道順を教えた", "は温かい茶を淹れて一息ついた",
        "は壊れた椅子の脚を直した", "は地図の端に小さな印を付けた"]


def prompt_tokens(srv, n, rng=None):
    """ちょうど n トークンの無害な日本語。先頭は毎回変わる。"""
    rng = rng or random.SystemRandom()
    text = f"記録番号{rng.randrange(10**12)}。"
    while True:
        text += "".join(f"{rng.choice(_SUBJ)}{rng.choice(_ACT)}。第{rng.randrange(1000)}日。"
                        for _ in range(max(2, n // 25)))
        ids = srv.tokenize(text)
        tail = srv.tokenize("\n\nここまでの記録をもとに、続きの物語を書いてください。\n")
        if len(ids) + len(tail) >= n:
            return [2] + ids[: n - len(tail) - 1] + tail


def med(xs):
    xs = [x for x in xs if x is not None]
    if not xs:
        return "-"
    return f"{statistics.median(xs):.3g} [{min(xs):.3g}..{max(xs):.3g}]"


def save(name, obj):
    with open(os.path.join(OUT, name + ".json"), "w", encoding="utf-8") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)
