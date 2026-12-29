package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"orcaport/internal/admin"
	"orcaport/internal/sched"
	"orcaport/internal/store"
)

const settingsFile = "settings.json"

// settingsStore は画面から変えられる設定。
type settingsStore struct {
	path   string
	models map[string]bool
	prices bool // 価格表を差し替えている。通貨を選べるのはこの時だけ

	mu  sync.Mutex
	cur admin.Settings
}

func defaultSettings(c *Config) admin.Settings {
	s := admin.Settings{
		Version:           1,
		GameMode:          admin.GameMode{Enabled: true, Apps: []string{}, GraceSeconds: 30},
		Schedule:          admin.Schedule{Background: []admin.Window{}},
		Thermal:           admin.Thermal{Enabled: true, StopC: 83, ResumeC: 75},
		IdleUnloadMinutes: 5,
		Cloud:             admin.Cloud{Policy: "saving", MonthlyLimit: 10, Currency: "USD"},
		Apps:              []admin.AppSetting{},
		Aliases:           maps.Clone(c.Aliases),
		DefaultModel:      c.DefaultModel,
	}
	if d := time.Duration(c.IdleUnload); d > 0 {
		s.IdleUnloadMinutes = max(int(d.Round(time.Minute)/time.Minute), 1)
	} else if d < 0 {
		s.IdleUnloadMinutes = 0
	}
	if s.Aliases == nil {
		s.Aliases = map[string]string{}
	}
	for _, app := range slices.Sorted(maps.Keys(c.AppClass)) {
		a := defaultApp(app)
		a.Class = className(sched.Class(c.AppClass[app]))
		s.Apps = append(s.Apps, a)
	}
	return s
}

func defaultApp(name string) admin.AppSetting { return admin.AppSetting{App: name, Class: "auto"} }

// openSettings は保存した設定を読む。壊れていれば既定値で始め、理由を返す。
func openSettings(c *Config) (*settingsStore, string) {
	s := &settingsStore{path: filepath.Join(c.Dir, settingsFile), models: c.modelNames(), prices: c.PriceFile != "", cur: defaultSettings(c)}
	saved := defaultSettings(c)
	saved.Aliases = nil
	err := store.LoadJSON(s.path, &saved)
	if errors.Is(err, fs.ErrNotExist) {
		return s, ""
	}
	if err != nil {
		return s, "画面の設定を読めないため、既定値で動きます: " + err.Error()
	}
	if saved.Aliases == nil {
		saved.Aliases = map[string]string{}
	}
	// 登録を外したモデルを指す指定は捨てる。既定が無ければ config.json の値を使う
	bad := checkNames(s.models, saved.Aliases, saved.DefaultModel)
	for field := range bad {
		if alias, ok := strings.CutPrefix(field, "aliases."); ok {
			delete(saved.Aliases, alias)
		}
	}
	if _, ok := checkNames(s.models, saved.Aliases, saved.DefaultModel)["defaultModel"]; ok || saved.DefaultModel == "" {
		saved.DefaultModel = s.cur.DefaultModel
	}
	problem := ""
	if f := validateSettings(&saved, s.models, s.prices); len(f) > 0 {
		return s, "画面の設定に不正な値があるため、既定値で動きます"
	}
	s.cur = saved
	return s, problem
}

// get は写しを返す。
func (s *settingsStore) get() admin.Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.cur)
}

func clone(v admin.Settings) admin.Settings {
	b, _ := json.Marshal(v)
	var out admin.Settings
	json.Unmarshal(b, &out)
	return out
}

// merge はオブジェクトを項目ごとに重ねる。配列と aliases は置き換える。
func merge(dst, src map[string]any) {
	for k, v := range src {
		from, ok1 := v.(map[string]any)
		to, ok2 := dst[k].(map[string]any)
		if ok1 && ok2 && k != "aliases" {
			merge(to, from)
			continue
		}
		dst[k] = v
	}
}

func invalid(fields map[string]string) *admin.Error {
	e := admin.NewError(400, "invalid", "設定に誤りがあります")
	e.Fields = fields
	return e
}

// patch は送られた項目だけを変えて保存し、前後の値を返す。
func (s *settingsStore) patch(body []byte) (before, after admin.Settings, err error) {
	var p map[string]any
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if d.Decode(&p) != nil || p == nil || d.More() {
		return before, after, admin.NewError(400, "invalid", "設定はオブジェクトで送ってください")
	}
	version, ok := p["version"].(json.Number)
	if !ok {
		return before, after, invalid(map[string]string{"version": "version が必要です"})
	}
	delete(p, "version")
	delete(p, "restartRequired")

	s.mu.Lock()
	defer s.mu.Unlock()
	before = clone(s.cur)
	if version.String() != fmt.Sprint(before.Version) {
		return before, after, admin.NewError(409, "conflict", "画面の表示後に設定が変わりました。読み直してください")
	}
	b, _ := json.Marshal(before)
	var all map[string]any
	d = json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	d.Decode(&all)
	merge(all, p)
	b, _ = json.Marshal(all)
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&after); err != nil {
		var t *json.UnmarshalTypeError
		if errors.As(err, &t) {
			return before, after, invalid(map[string]string{t.Field: "値の型が違います"})
		}
		if f, found := strings.CutPrefix(err.Error(), "json: unknown field "); found {
			return before, after, invalid(map[string]string{strings.Trim(f, `"`): "この項目はありません"})
		}
		return before, after, admin.NewError(400, "invalid", "設定を読めません")
	}
	after.Version = before.Version + 1
	after.GameMode.Suggestion = nil
	if f := validateSettings(&after, s.models, s.prices); len(f) > 0 {
		return before, after, invalid(f)
	}
	if err := store.SaveJSON(s.path, after); err != nil {
		return before, after, admin.NewError(500, "internal", "設定を保存できません")
	}
	s.cur = clone(after)
	return before, after, nil
}

// minutes は "HH:MM" を0時からの分にする。
func minutes(v string) (int, bool) {
	t, err := time.Parse("15:04", v)
	return t.Hour()*60 + t.Minute(), err == nil
}

// validateSettings は値を確かめ、項目ごとの理由を返す。空の配列は [] にそろえる。
func validateSettings(s *admin.Settings, models map[string]bool, anyCurrency bool) map[string]string {
	bad := checkNames(models, s.Aliases, s.DefaultModel)
	if s.GameMode.Apps == nil {
		s.GameMode.Apps = []string{}
	}
	if s.Schedule.Background == nil {
		s.Schedule.Background = []admin.Window{}
	}
	if s.Apps == nil {
		s.Apps = []admin.AppSetting{}
	}
	if s.Aliases == nil {
		s.Aliases = map[string]string{}
	}
	if len(s.GameMode.Apps) > 100 {
		bad["gameMode.apps"] = "100件までです"
	}
	for _, n := range s.GameMode.Apps {
		if n == "" || len(n) > 128 || strings.ContainsAny(n, `\/`) {
			bad["gameMode.apps"] = "実行ファイル名(例: game.exe)で指定してください"
		}
	}
	if g := s.GameMode.GraceSeconds; g < 0 || g > 3600 {
		bad["gameMode.graceSeconds"] = "0〜3600秒で指定してください"
	}
	if len(s.Schedule.Background) > 50 {
		bad["schedule.background"] = "50件までです"
	}
	for i, w := range s.Schedule.Background {
		key := fmt.Sprintf("schedule.background.%d", i)
		if _, ok := minutes(w.From); !ok {
			bad[key+".from"] = `"23:00" の形で指定してください`
		}
		if _, ok := minutes(w.To); !ok {
			bad[key+".to"] = `"07:00" の形で指定してください`
		}
		for _, day := range w.Days {
			if day < 0 || day > 6 {
				bad[key+".days"] = "曜日は0(日)〜6(土)です"
			}
		}
	}
	if s.Schedule.Enabled && len(s.Schedule.Background) == 0 {
		bad["schedule.background"] = "有効にするには時間帯を1つ以上指定してください"
	}
	if t := s.Thermal; t.StopC < 50 || t.StopC > 110 {
		bad["thermal.stopC"] = "50〜110で指定してください"
	} else if t.ResumeC < 30 || t.ResumeC >= t.StopC {
		bad["thermal.resumeC"] = "30以上で、停止の温度より低くしてください"
	}
	if s.IdleUnloadMinutes < 0 || s.IdleUnloadMinutes > 1440 {
		bad["idleUnloadMinutes"] = "0(降ろさない)〜1440分で指定してください"
	}
	switch s.Cloud.Policy {
	case "saving", "fast", "quality":
	default:
		bad["cloud.policy"] = "saving / fast / quality のいずれかです"
	}
	if v := s.Cloud.MonthlyLimit; !(v >= 0 && v <= 1e9) {
		bad["cloud.monthlyLimit"] = "0(上限なし)以上で指定してください"
	}
	if c := s.Cloud.Currency; len(c) != 3 || strings.ToUpper(c) != c {
		bad["cloud.currency"] = "USD のような3文字で指定してください"
	} else if c != "USD" && !anyCurrency {
		bad["cloud.currency"] = "同梱の価格表は USD だけです。換算はしません"
	}
	if len(s.Apps) > 200 {
		bad["apps"] = "200件までです"
	}
	seen := map[string]bool{}
	for i, a := range s.Apps {
		key := fmt.Sprintf("apps.%d", i)
		if a.App == "" || len(a.App) > 128 || seen[a.App] {
			bad[key+".app"] = "アプリ名が空か、長すぎるか、重複しています"
		}
		seen[a.App] = true
		if _, ok := appClasses[a.Class]; !ok && a.Class != "auto" {
			bad[key+".class"] = "auto / background / normal / interactive のいずれかです"
		}
		if a.MonthlyLimit != nil && !(*a.MonthlyLimit > 0 && *a.MonthlyLimit <= 1e9) {
			bad[key+".monthlyLimit"] = "0より大きい値か null です。使わせない場合は外部送信を切ってください"
		}
	}
	return bad
}

// CheckSettings は画面の設定を読めるかを確かめ、問題があれば返す。
func CheckSettings(c Config) string {
	// 壊れたファイルは読むと退避されるので、写しを調べる
	b, err := os.ReadFile(filepath.Join(c.Dir, settingsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	tmp, terr := os.MkdirTemp("", "orcaport-check-*")
	if err != nil || terr != nil {
		return "画面の設定を読めません"
	}
	defer os.RemoveAll(tmp)
	if os.WriteFile(filepath.Join(tmp, settingsFile), b, 0o600) != nil {
		return "画面の設定を確かめられません"
	}
	c.Dir = tmp
	_, problem := openSettings(&c)
	return problem
}
