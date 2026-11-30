package codearts

import (
	"net/http"
	"testing"
)

func TestParseChatErrorRecognizesCodeArtsCreditsExhausted(t *testing.T) {
	body := []byte(`{"text":"[DONE]","error_code":"TM.00001050","error_msg":"您的积分已耗尽，请关注活动积分领取活动或者[升级套餐](https://console.huaweicloud.com/devcloud/)。"}`)
	fault := ParseChatError(body)
	if fault == nil {
		t.Fatal("expected ChatError for TM.00001050 credits exhausted")
	}
	if fault.Status != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want %d", fault.Status, http.StatusPaymentRequired)
	}
	if fault.Code != "TM.00001050" {
		t.Fatalf("code = %q, want TM.00001050", fault.Code)
	}

	plain := ParseChatError([]byte(`{"error_code":"TM.00001050","error_msg":"invalid request parameters"}`))
	if plain == nil {
		t.Fatal("expected ChatError for plain TM.00001050")
	}
	if plain.Status == http.StatusPaymentRequired {
		t.Fatalf("plain TM.00001050 must not be classified as 402")
	}
}
