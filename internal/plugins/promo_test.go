package plugins

import (
	"testing"
	"time"
)

func TestPromoActive(t *testing.T) {
	paid := Manifest{Tier: "paid", PriceCNY: 19, FreeUntil: "2028-01-01"}
	cases := []struct {
		name string
		at   time.Time
		want bool
	}{
		{"免费期内", time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local), true},
		{"截止前一天最后一秒", time.Date(2027, 12, 31, 23, 59, 59, 0, time.Local), true},
		{"截止当天零点", time.Date(2028, 1, 1, 0, 0, 0, 0, time.Local), false},
		{"截止之后", time.Date(2028, 3, 1, 12, 0, 0, 0, time.Local), false},
	}
	for _, c := range cases {
		if got := paid.PromoActive(c.at); got != c.want {
			t.Errorf("%s：PromoActive=%v，期望 %v", c.name, got, c.want)
		}
	}
}

func TestPromoActiveRejectsBadConfig(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)
	bad := []Manifest{
		{Tier: "free", FreeUntil: "2028-01-01"}, // 免费插件没有「限免」一说
		{Tier: "paid"},                          // 没写截止日
		{Tier: "paid", FreeUntil: "2028/01/01"}, // 格式不对，按没写处理
		{Tier: "paid", FreeUntil: "2027-13-01"}, // 月份非法
	}
	for _, m := range bad {
		if m.PromoActive(now) {
			t.Errorf("PromoActive 应为 false：tier=%q freeUntil=%q", m.Tier, m.FreeUntil)
		}
	}
}

func TestNeedsLicense(t *testing.T) {
	now := time.Date(2026, 12, 11, 0, 0, 0, 0, time.Local)
	later := time.Date(2028, 6, 1, 0, 0, 0, 0, time.Local)

	promo := Manifest{Tier: "paid", PriceCNY: 19, FreeUntil: "2028-01-01"}
	if promo.NeedsLicense(now) {
		t.Error("免费期内的收费插件不该要求授权码")
	}
	if !promo.NeedsLicense(later) {
		t.Error("免费期结束后必须要求授权码")
	}

	free := Manifest{Tier: "free"}
	if free.NeedsLicense(now) {
		t.Error("免费插件不该要求授权码")
	}

	// 显式声明 requires.license 的插件，即使标成免费也仍然要码
	strict := Manifest{Tier: "free", Requires: Requirements{License: true}}
	if !strict.NeedsLicense(now) {
		t.Error("requires.license=true 时任何时间都要授权码")
	}

	// 老式收费插件（不写 freeUntil）直接收费
	paid := Manifest{Tier: "paid", PriceCNY: 199}
	if !paid.NeedsLicense(now) {
		t.Error("没有免费期的收费插件必须要求授权码")
	}
}
