package engineget

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Kind は llama-server のビルドの種類。
type Kind string

const (
	CUDA13 Kind = "cuda-13"
	CUDA12 Kind = "cuda-12"
	Vulkan Kind = "vulkan"
	CPU    Kind = "cpu"
)

// Detect はこのPCに合う種類を選ぶ。
func Detect(ctx context.Context) Kind {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=driver_version,compute_cap", "--format=csv,noheader")
	hide(cmd)
	out, err := cmd.Output()
	if err != nil {
		// compute_cap を知らない古い nvidia-smi
		cmd = exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=driver_version", "--format=csv,noheader")
		hide(cmd)
		out, err = cmd.Output()
	}
	root := os.Getenv("SystemRoot")
	_, verr := os.Stat(filepath.Join(root, "System32", "vulkan-1.dll"))
	smi := ""
	if err == nil {
		smi = string(out)
	}
	return choose(smi, root != "" && verr == nil)
}

// choose は nvidia-smi の出力("ドライバー版, 計算能力")と Vulkan の有無から決める。
// CUDA 13 はドライバー580以上と計算能力7.5以上、CUDA 12.4 はドライバー551以上が要る。
func choose(smi string, vulkan bool) Kind {
	line, _, _ := strings.Cut(strings.TrimSpace(smi), "\n")
	driver, capability, _ := strings.Cut(line, ",")
	major, _, _ := strings.Cut(strings.TrimSpace(driver), ".")
	v, _ := strconv.Atoi(major)
	c, _ := strconv.ParseFloat(strings.TrimSpace(capability), 64)
	switch {
	case v >= 580 && c >= 7.5:
		return CUDA13
	case v >= 551:
		return CUDA12
	case vulkan:
		return Vulkan
	}
	return CPU
}
