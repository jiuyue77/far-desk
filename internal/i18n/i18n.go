// Package i18n 提供内嵌语言包与取词接口。
//
// 语言包为扁平 JSON（点分 key），通过 go:embed 内嵌进二进制；
// 新增语言只需新增 assets/<lang>.json，无需修改代码。
package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

//go:embed assets/*.json
var packs embed.FS

// Default 默认语言
const Default = "zh-CN"

var (
	mu      sync.RWMutex
	current = Default
	tables  = map[string]map[string]string{}
)

func init() {
	entries, err := packs.ReadDir("assets")
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := packs.ReadFile("assets/" + e.Name())
		if err != nil {
			continue
		}
		m := map[string]string{}
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		lang := strings.TrimSuffix(e.Name(), ".json")
		tables[lang] = m
	}
	if _, ok := tables[current]; !ok && len(tables) > 0 {
		langs := Languages()
		if len(langs) > 0 {
			current = langs[0]
		}
	}
}

// Languages 返回已内嵌的语言列表（排序）
func Languages() []string {
	out := make([]string, 0, len(tables))
	for k := range tables {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// displayNames 语言代码对应的本地名称；未登记的语言直接显示代码。
var displayNames = map[string]string{
	"zh-CN": "简体中文",
	"en-US": "English",
}

// DisplayName 返回语言的显示名称，供语言选择列表使用。
func DisplayName(lang string) string {
	if name, ok := displayNames[lang]; ok {
		return name
	}
	return lang
}

// SetLang 切换当前语言；未知语言回退默认值。
func SetLang(lang string) {
	if lang == "" {
		lang = Default
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := tables[lang]; !ok {
		lang = Default
	}
	if _, ok := tables[lang]; !ok {
		return
	}
	current = lang
}

// Lang 返回当前语言
func Lang() string {
	mu.RLock()
	defer mu.RUnlock()
	return current
}

// T 取词。缺失时回退默认语言，最后回退 key 本身。
//
// 可选参数为成对的占位符名与值，例如 T("status.connecting", "ip", "192.168.1.5")。
func T(key string, kv ...string) string {
	mu.RLock()
	table := tables[current]
	fallback := tables[Default]
	lang := current
	mu.RUnlock()

	text, ok := table[key]
	if !ok || text == "" {
		if t, ok := fallback[key]; ok {
			text = t
		} else {
			text = key
		}
	}
	_ = lang

	if len(kv) >= 2 {
		pairs := make([]string, 0, len(kv)/2*2)
		for i := 0; i+1 < len(kv); i += 2 {
			pairs = append(pairs, "{"+kv[i]+"}", kv[i+1])
		}
		text = strings.NewReplacer(pairs...).Replace(text)
	}
	return text
}

// Tf 以格式化方式附加参数（在 T 的基础上做 fmt.Sprintf）。
func Tf(key string, args ...interface{}) string {
	return fmt.Sprintf(T(key), args...)
}
