package core

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type Language uint8

const (
	LanguageZh Language = iota
	LanguageEn
)

func (l Language) Code() string {
	if l == LanguageEn {
		return "en"
	}
	return "zh"
}

func (l Language) ShortName() string {
	if l == LanguageEn {
		return "EN"
	}
	return "中"
}

func (l Language) Toggle() Language {
	if l == LanguageEn {
		return LanguageZh
	}
	return LanguageEn
}

// 与 Rust 版 settings.json 的枚举名保持一致。
func (l Language) MarshalJSON() ([]byte, error) {
	if l == LanguageEn {
		return []byte(`"En"`), nil
	}
	return []byte(`"Zh"`), nil
}

func (l *Language) UnmarshalJSON(b []byte) error {
	var name string
	if err := json.Unmarshal(b, &name); err != nil {
		return err
	}
	switch name {
	case "Zh":
		*l = LanguageZh
	case "En":
		*l = LanguageEn
	default:
		return fmt.Errorf("未知语言：%s", name)
	}
	return nil
}

// LanguageFromLocaleTag 从 POSIX/BCP-47 风格的语言标记推断：zh 开头算中文，其余英文。
func LanguageFromLocaleTag(tag string) Language {
	head, _, _ := strings.Cut(tag, "-")
	for _, sep := range []string{"_", ".", "@", ","} {
		head, _, _ = strings.Cut(head, sep)
	}
	if strings.EqualFold(strings.TrimSpace(head), "zh") {
		return LanguageZh
	}
	return LanguageEn
}

func posixLocaleTag() string {
	for _, k := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// Text 是一条随数据一起走的双语文案。
type Text struct {
	Zh, En string
}

func NewText(zh, en string) Text { return Text{Zh: zh, En: en} }

func SameText(s string) Text { return Text{Zh: s, En: s} }

func (t Text) Get(l Language) string {
	if l == LanguageEn {
		return t.En
	}
	return t.Zh
}

func Bilingual(f func(Language) string) Text {
	return Text{Zh: f(LanguageZh), En: f(LanguageEn)}
}
