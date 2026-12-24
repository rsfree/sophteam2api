package code

import (
	"encoding/json"
	"testing"
)

// 引擎目录项（available_models_update）除名称/倍率外还带窗口元数据：
// maxInputTokens / maxOutputTokens / availableContextWindows / defaultContextWindow /
// originPriceFactor，Model 必须原样解码出来透传给面板。
func TestModelCatalogFieldsDecode(t *testing.T) {
	line := `{"value":"gmodel","displayName":"GLM-5.3","priceFactor":0.8,"originPriceFactor":1,
		"scene":"service_account","isDefault":false,"maxInputTokens":180000,"maxOutputTokens":32000,
		"availableContextWindows":[200000,400000,1000000],"defaultContextWindow":200000}`
	var m Model
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatal(err)
	}
	if m.Value != "gmodel" || m.DisplayName != "GLM-5.3" || m.PriceFactor != 0.8 || m.OriginPriceFactor != 1 ||
		m.MaxInputTokens != 180000 || m.MaxOutputTokens != 32000 || m.DefaultContextWindow != 200000 ||
		len(m.AvailableContextWindows) != 3 || m.AvailableContextWindows[2] != 1000000 || m.Scene != "service_account" {
		t.Fatalf("目录字段解码不完整: %+v", m)
	}
	// 只有旧字段的条目（无窗口元数据）也能解出来，不报错、窗口字段为零值。
	var old Model
	if err := json.Unmarshal([]byte(`{"value":"auto","displayName":"Auto","priceFactor":0.3,"isDefault":true}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.MaxInputTokens != 0 || old.AvailableContextWindows != nil || !old.IsDefault {
		t.Fatalf("旧条目解码异常: %+v", old)
	}
}
