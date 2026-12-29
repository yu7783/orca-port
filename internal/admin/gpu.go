package admin

import "orcaport/internal/hostmon"

// GPU は GPU の状態。取れない項目は nil にし、0で代用しない。
type GPU struct {
	Available  bool `json:"available"`
	Util       *int `json:"util,omitempty"`
	MemUsedMB  *int `json:"memUsedMB,omitempty"`
	MemTotalMB *int `json:"memTotalMB,omitempty"`
	TempC      *int `json:"tempC,omitempty"`
}

// Sampler は見ている人がいる間だけ測る。*hostmon.Sampler が実装する。
type Sampler interface {
	Subscribe() (<-chan hostmon.Stats, func())
	Latest() (hostmon.Stats, bool)
}

// gpuOf は1枚目のGPUを画面の形にする。温度は一番熱いもの。
func gpuOf(s hostmon.Stats) GPU {
	if len(s.GPUs) == 0 {
		return GPU{}
	}
	g := s.GPUs[0]
	v := GPU{Util: g.Util, MemUsedMB: g.MemUsedMB, MemTotalMB: g.MemTotalMB, TempC: s.MaxTemp()}
	v.Available = v.Util != nil || v.MemUsedMB != nil || v.TempC != nil
	return v
}
