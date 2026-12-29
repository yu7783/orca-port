package app

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strings"
)

// GGUF の先頭にある情報だけを読む。壊れたファイルで止まらないよう、読む量に上限を置く。
const (
	ggufMaxRead   = 64 << 20
	ggufMaxKeys   = 10000
	ggufMaxString = 1 << 20
	ggufMaxArray  = 1 << 24
)

var (
	errNotGGUF = errors.New("GGUF ではありません")
	errGGUF    = errors.New("GGUF が壊れています")
)

type ggufInfo struct {
	Arch, Name, Template string
	CtxLength, Layers    int
	Pooling, FIM         bool
}

// capabilities はテンプレートなどから分かる能力。
func (g ggufInfo) capabilities() []string {
	out := []string{}
	if g.Pooling {
		return append(out, "embedding")
	}
	if strings.Contains(g.Template, "tools") {
		out = append(out, "tools")
	}
	if strings.Contains(g.Template, "<think>") || strings.Contains(g.Template, "enable_thinking") {
		out = append(out, "thinking")
	}
	if g.FIM {
		out = append(out, "insert")
	}
	return out
}

type ggufReader struct {
	r    *bufio.Reader
	left int64
	err  error
}

func (g *ggufReader) read(b []byte) {
	if g.err != nil {
		clear(b)
		return
	}
	if g.left -= int64(len(b)); g.left < 0 {
		g.err = errGGUF
	} else if _, err := io.ReadFull(g.r, b); err != nil {
		g.err = errGGUF
	}
}

func (g *ggufReader) uint(n int) uint64 {
	var b [8]byte
	g.read(b[:n])
	return binary.LittleEndian.Uint64(b[:])
}

func (g *ggufReader) skip(n uint64) {
	if g.err != nil {
		return
	}
	if n > uint64(g.left) {
		g.err = errGGUF
		return
	}
	g.left -= int64(n)
	if _, err := g.r.Discard(int(n)); err != nil {
		g.err = errGGUF
	}
}

// str は文字列を読む。keep が false なら読み飛ばす。
func (g *ggufReader) str(keep bool) string {
	n := g.uint(8)
	if !keep || n > ggufMaxString {
		g.skip(n)
		return ""
	}
	b := make([]byte, n)
	g.read(b)
	return string(b)
}

var ggufSizes = map[uint64]uint64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// value は値を1つ進む。文字列と整数だけを返す。
func (g *ggufReader) value(typ uint64, keep bool, depth int) (string, uint64) {
	switch {
	case typ == 8:
		return g.str(keep), 0
	case typ == 9:
		elem, n := g.uint(4), g.uint(8)
		if depth > 1 || n > ggufMaxArray {
			g.err = errGGUF
			return "", 0
		}
		if size, ok := ggufSizes[elem]; ok {
			g.skip(n * size)
			return "", 0
		}
		for i := uint64(0); i < n && g.err == nil; i++ {
			g.value(elem, false, depth+1)
		}
		return "", 0
	}
	size, ok := ggufSizes[typ]
	if !ok {
		g.err = errGGUF
		return "", 0
	}
	return "", g.uint(int(size))
}

func readGGUF(path string) (ggufInfo, int64, error) {
	var info ggufInfo
	f, err := os.Open(path)
	if err != nil {
		return info, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return info, 0, errNotGGUF
	}
	g := &ggufReader{r: bufio.NewReader(f), left: ggufMaxRead}
	var magic [4]byte
	g.read(magic[:])
	if g.err != nil || string(magic[:]) != "GGUF" {
		return info, 0, errNotGGUF
	}
	if v := g.uint(4); v < 2 || v > 3 {
		return info, 0, errGGUF
	}
	g.uint(8) // テンソルの数
	keys := g.uint(8)
	if keys > ggufMaxKeys {
		return info, 0, errGGUF
	}
	numbers := map[string]uint64{}
	for i := uint64(0); i < keys && g.err == nil; i++ {
		key := g.str(true)
		typ := g.uint(4)
		keep := key == "general.architecture" || key == "general.name" || key == "tokenizer.chat_template"
		s, n := g.value(typ, keep, 0)
		switch {
		case key == "general.architecture":
			info.Arch = s
		case key == "general.name":
			info.Name = s
		case key == "tokenizer.chat_template":
			info.Template = s
		case key == "tokenizer.ggml.fim_pre_token_id":
			info.FIM = true
		case strings.HasSuffix(key, ".context_length"), strings.HasSuffix(key, ".block_count"), strings.HasSuffix(key, ".pooling_type"):
			numbers[key] = n
		}
	}
	if g.err != nil {
		return ggufInfo{}, 0, g.err
	}
	number := func(k string) int { return int(min(numbers[info.Arch+k], 1<<30)) }
	info.CtxLength, info.Layers = number(".context_length"), number(".block_count")
	info.Pooling = number(".pooling_type") > 0
	return info, st.Size(), nil
}
