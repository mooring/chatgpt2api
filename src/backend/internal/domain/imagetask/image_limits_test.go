package imagetask

import (
	"testing"
	"time"
)

func TestClassifyAssistantNoImageTextPolicyVetoesQuota(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	// Policy wording wins even when quota wording is also present.
	c := ClassifyAssistantNoImageText("I can't create that image because it violates our content policy. You have also reached your image limit.", now)
	if c.Kind != LimitPolicy {
		t.Fatalf("expected policy veto, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("抱歉，该请求违反内容政策，无法生成此类图片；您的图片额度也已用完。", now)
	if c.Kind != LimitPolicy {
		t.Fatalf("expected zh policy veto, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("抱歉，該請求違反內容政策，無法生成此類圖片。", now)
	if c.Kind != LimitPolicy {
		t.Fatalf("expected tw policy veto, got %+v", c)
	}
}

func TestClassifyAssistantNoImageTextQuotaWithRelativeDuration(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	c := ClassifyAssistantNoImageText("You've reached your image generation limit. Please try again in 2 hours.", now)
	if c.Kind != LimitQuota || c.Track != "image" || c.RetryAfterSecs != 2*3600 {
		t.Fatalf("expected quota 2h, got %+v", c)
	}
	if len(c.LadderMins) != 4 || c.LadderMins[0] != 15 || c.LadderMins[3] != 120 {
		t.Fatalf("quota ladder must be 15/30/60/120, got %v", c.LadderMins)
	}
	c = ClassifyAssistantNoImageText("您的图片生成额度已用完，请在30分钟后再试。", now)
	if c.Kind != LimitQuota || c.RetryAfterSecs != 1800 {
		t.Fatalf("expected zh quota 30m, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("您的圖片額度已用完，請於兩小時後再試。", now)
	if c.Kind != LimitQuota || c.RetryAfterSecs != 2*3600 {
		t.Fatalf("expected tw quota 2h, got %+v", c)
	}
}

func TestClassifyAssistantNoImageTextFrequencyTechnicalUnknown(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	c := ClassifyAssistantNoImageText("Too many requests. Please slow down and try again in 10 minutes.", now)
	if c.Kind != LimitFrequency || c.RetryAfterSecs != 600 || c.LadderMins[0] != 3 || c.LadderMins[3] != 30 {
		t.Fatalf("expected frequency 10m ladder 3/6/15/30, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("请求过于频繁，请稍后再试。", now)
	if c.Kind != LimitFrequency {
		t.Fatalf("expected zh frequency, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("Something went wrong while generating the image. Please try again.", now)
	if c.Kind != LimitTechnical {
		t.Fatalf("expected technical, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("图片生成失败，系统出现错误。", now)
	if c.Kind != LimitTechnical {
		t.Fatalf("expected zh technical, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("Here is a description of a cat sitting on a mat.", now)
	if c.Kind != LimitUnknown {
		t.Fatalf("expected unknown, got %+v", c)
	}
}

func TestClassifyAssistantNoImageTextExactTimeAndClamp(t *testing.T) {
	// 2026-12-21 12:00 UTC = 20:00 Asia/Shanghai.
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	c := ClassifyAssistantNoImageText("You've hit the image limit. It resets at 9:30 PM.", now)
	if c.Kind != LimitQuota || c.RetryAfterSecs != 90*60 {
		t.Fatalf("expected quota reset 21:30 Shanghai (90m), got %+v", c)
	}
	c = ClassifyAssistantNoImageText("图片额度已达上限，明天上午9点恢复。", now)
	// Tomorrow 09:00 Shanghai is 13h after 20:00 Shanghai.
	if c.Kind != LimitQuota || c.RetryAfterSecs != 13*3600 {
		t.Fatalf("expected quota tomorrow 09:00 Shanghai (13h), got %+v", c)
	}
	c = ClassifyAssistantNoImageText("You've reached your limit. Try again in 90 days.", now)
	if c.RetryAfterSecs <= 0 || c.RetryAfterSecs > 7*24*3600 {
		t.Fatalf("quota retry must clamp to <=7d, got %+v", c)
	}
	c = ClassifyAssistantNoImageText("Too many requests, retry in 5 seconds.", now)
	if c.RetryAfterSecs < 30 {
		t.Fatalf("frequency retry must clamp to >=30s, got %+v", c)
	}
}

func TestClassifyUpstreamLimitError(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	c := ClassifyUpstreamLimitError(429, "http_429", "rate limited", 240, now)
	if c.Kind != LimitFrequency || c.Track != "image" || c.RetryAfterSecs != 240 ||
		len(c.LadderMins) != 4 || c.LadderMins[0] != 3 || c.LadderMins[3] != 60 {
		t.Fatalf("expected http429 ladder 3/10/30/60 with Retry-After, got %+v", c)
	}
	c = ClassifyUpstreamLimitError(429, "upload_protection_limit_exceeded", "upload protection limit exceeded", 0, now)
	if c.Kind != LimitUpload || c.Track != "upload" || c.LadderMins[0] != 5 || c.LadderMins[3] != 60 {
		t.Fatalf("expected upload track ladder 5/15/30/60, got %+v", c)
	}
	c = ClassifyUpstreamLimitError(400, "http_400", `{"code":"upload_protection_limit_exceeded"}`, 0, now)
	if c.Kind != LimitUpload || c.Track != "upload" {
		t.Fatalf("upload code in message must route to upload track, got %+v", c)
	}
	c = ClassifyUpstreamLimitError(403, "http_403", "Unusual activity detected", 0, now)
	if c.Kind != LimitFrequency || c.Track != "image" {
		t.Fatalf("expected unusual activity frequency cooldown, got %+v", c)
	}
	c = ClassifyUpstreamLimitError(500, "http_500", "internal error", 0, now)
	if c.Kind != LimitUnknown {
		t.Fatalf("expected unknown for plain 500, got %+v", c)
	}
}
