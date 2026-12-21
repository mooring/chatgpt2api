package imagetask

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Dual-track dynamic cooldown classification (upstream 1815651 port).
//
// Assistant no-image text and upstream limit errors are classified into a
// limit kind plus the cooldown track they belong to. Explicit recovery
// hints in the text (relative durations, exact clock times, Retry-After)
// win over the per-kind backoff ladder; the ladder is indexed by the
// account's stored cooldown streak in account.FinishImageLease.

type LimitKind string

const (
	LimitUnknown   LimitKind = "unknown"
	LimitPolicy    LimitKind = "policy"
	LimitQuota     LimitKind = "quota"
	LimitFrequency LimitKind = "frequency"
	LimitTechnical LimitKind = "technical"
	LimitUpload    LimitKind = "upload"
)

// Backoff ladders in minutes, indexed by cooldown streak (clamped to last).
var (
	quotaLadderMins     = []int{15, 30, 60, 120}
	frequencyLadderMins = []int{3, 6, 15, 30}
	uploadLadderMins    = []int{5, 15, 30, 60}
	http429LadderMins   = []int{3, 10, 30, 60}
)

type LimitClassification struct {
	Kind           LimitKind
	Track          string // "image" | "upload" | "" (no cooldown)
	Reason         string // stable reason code stored on the account
	RetryAfterSecs int64  // explicit hint, clamped; 0 = use LadderMins
	LadderMins     []int
}

var (
	policyRe = regexp.MustCompile(`(?i)content policy|safety policy|policy violation|violates? (our|the) polic|disallowed content|inappropriate content|not allowed to (create|generate)|can'?t (create|generate) (that|this|such)|refus(e|al) to (create|generate)|违反.{0,6}政策|違反.{0,6}政策|内容政策|內容政策|不符合.{0,6}政策|安全政策|敏感内容|敏感內容|涉及敏感|无法生成此类|無法生成此類|不允许生成|不允許生成|拒绝生成|拒絕生成|包含色情|包含暴力`)
	quotaRe  = regexp.MustCompile(`(?i)reached (your|the).{0,24}limit|hit (your|the).{0,24}limit|image (generation )?limit|generation limit|daily limit|quota|out of (image|generation)|limit (will )?reset|额度|額度|次数已用完|次數已用完|已达上限|已達上限|达到上限|達到上限|生成次数|生成次數|次数不足|次數不足`)
	freqRe   = regexp.MustCompile(`(?i)too many requests|rate.?limit|slow down|unusual activity|请求过于频繁|請求過於頻繁|操作过于频繁|操作過於頻繁|频率限制|頻率限制|异常活动|異常活動|稍后再试|稍後再試|请稍后|請稍後`)
	techRe   = regexp.MustCompile(`(?i)something went wrong|error occurred|failed to generate|generation failed|unable to generate|can'?t generate (images? )?right now|生成失败|生成失敗|出现错误|出現錯誤|系统错误|系統錯誤|服务异常|服務異常|暂时无法|暫時無法`)
)

// ClassifyAssistantNoImageText classifies assistant text returned instead of
// an image. Precedence is strict: policy refusal vetoes everything, then
// quota, then frequency, then technical, else unknown. Policy and
// technical/unknown results carry no cooldown track.
func ClassifyAssistantNoImageText(text string, now time.Time) LimitClassification {
	t := strings.TrimSpace(text)
	switch {
	case t == "":
		return LimitClassification{Kind: LimitUnknown, Reason: "unknown"}
	case policyRe.MatchString(t):
		return LimitClassification{Kind: LimitPolicy, Reason: "policy_refusal"}
	case quotaRe.MatchString(t):
		return LimitClassification{
			Kind: LimitQuota, Track: "image", Reason: "image_quota",
			RetryAfterSecs: clampRetrySecs(parseRecoveryHintSecs(t, now), LimitQuota),
			LadderMins:     quotaLadderMins,
		}
	case freqRe.MatchString(t):
		return LimitClassification{
			Kind: LimitFrequency, Track: "image", Reason: "image_frequency",
			RetryAfterSecs: clampRetrySecs(parseRecoveryHintSecs(t, now), LimitFrequency),
			LadderMins:     frequencyLadderMins,
		}
	case techRe.MatchString(t):
		return LimitClassification{Kind: LimitTechnical, Reason: "technical_error"}
	default:
		return LimitClassification{Kind: LimitUnknown, Reason: "unknown"}
	}
}

// ClassifyUpstreamLimitError classifies an upstream HTTP error.
// upload_protection_limit_exceeded always lands on the upload track, even
// when it arrives on a non-429 status or only inside the message body.
func ClassifyUpstreamLimitError(statusCode int, code, message string, retryAfterSecs int64, now time.Time) LimitClassification {
	blob := strings.ToLower(code + " " + message)
	if strings.Contains(blob, "upload_protection_limit_exceeded") ||
		strings.Contains(blob, "upload protection limit") {
		return LimitClassification{
			Kind: LimitUpload, Track: "upload", Reason: "upload_limit",
			RetryAfterSecs: clampRetrySecs(firstPositive(retryAfterSecs, parseRecoveryHintSecs(message, now)), LimitUpload),
			LadderMins:     uploadLadderMins,
		}
	}
	// Textual quota/frequency signals (e.g. 403 unusual activity) cool the
	// image track with their own ladders.
	if c := ClassifyAssistantNoImageText(message, now); c.Kind == LimitQuota || c.Kind == LimitFrequency {
		if retryAfterSecs > 0 {
			c.RetryAfterSecs = clampRetrySecs(retryAfterSecs, c.Kind)
		}
		if statusCode == 429 && c.Kind == LimitFrequency {
			c.Reason = "http_429"
			c.LadderMins = http429LadderMins
		}
		return c
	}
	if statusCode == 429 {
		return LimitClassification{
			Kind: LimitFrequency, Track: "image", Reason: "http_429",
			RetryAfterSecs: clampRetrySecs(firstPositive(retryAfterSecs, parseRecoveryHintSecs(message, now)), LimitFrequency),
			LadderMins:     http429LadderMins,
		}
	}
	return LimitClassification{Kind: LimitUnknown, Reason: "unknown"}
}

func firstPositive(a, b int64) int64 {
	if a > 0 {
		return a
	}
	return b
}

// clampRetrySecs bounds explicit recovery hints so a bogus upstream hint
// can neither hot-loop selection nor bench an account indefinitely.
func clampRetrySecs(secs int64, kind LimitKind) int64 {
	if secs <= 0 {
		return 0
	}
	max := int64(24 * 3600)
	switch kind {
	case LimitQuota:
		max = 7 * 24 * 3600
	case LimitFrequency:
		max = 6 * 3600
	}
	if secs < 30 {
		return 30
	}
	if secs > max {
		return max
	}
	return secs
}

var shanghaiLoc = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*3600)
	}
	return loc
}()

var (
	relENRe   = regexp.MustCompile(`(?i)(?:in|after|wait|for)\s+(\d+(?:\.\d+)?)\s*(seconds?|secs?|minutes?|mins?|hours?|hrs?|days?)`)
	relEN2Re  = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(seconds?|secs?|minutes?|mins?|hours?|hrs?|days?)\s+(?:later|from now)`)
	relZHRe   = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?|[一二两兩三四五六七八九十]+)\s*(秒|分钟|分鐘|小时|小時|天)\s*(?:后|後|之后|之後)`)
	isoTimeRe = regexp.MustCompile(`(\d{4})[-/](\d{1,2})[-/](\d{1,2})[ T](\d{1,2}):(\d{2})`)
	clockENRe = regexp.MustCompile(`(?i)(?:at|until|before)\s+(\d{1,2})(?::(\d{2}))?\s*(am|pm)?\b`)
	clockZHRe = regexp.MustCompile(`(明天|明日|今天|今日)?\s*(上午|早上|中午|下午|晚上|夜里|夜裡)?\s*(\d{1,2}|[一二两兩三四五六七八九十]+)\s*[点點](?:\s*(\d{1,2}|[一二两兩三四五六七八九十]+)\s*分?)?`)
)

// parseRecoveryHintSecs extracts an explicit recovery delay from limit
// text: relative durations first, then exact clock times interpreted in
// Asia/Shanghai. Returns 0 when no usable hint is present.
func parseRecoveryHintSecs(text string, now time.Time) int64 {
	if strings.Contains(text, "半小时") || strings.Contains(text, "半小時") {
		return 1800
	}
	if m := relENRe.FindStringSubmatch(text); m != nil {
		return durationSecs(m[1], m[2])
	}
	if m := relEN2Re.FindStringSubmatch(text); m != nil {
		return durationSecs(m[1], m[2])
	}
	if m := relZHRe.FindStringSubmatch(text); m != nil {
		return durationSecs(m[1], m[2])
	}
	nowSH := now.In(shanghaiLoc)
	if m := isoTimeRe.FindStringSubmatch(text); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		h, _ := strconv.Atoi(m[4])
		mi, _ := strconv.Atoi(m[5])
		target := time.Date(y, time.Month(mo), d, h, mi, 0, 0, shanghaiLoc)
		if secs := int64(target.Sub(nowSH).Seconds()); secs > 0 {
			return secs
		}
		return 0
	}
	if m := clockZHRe.FindStringSubmatch(text); m != nil {
		hour := parseZHNumber(m[3])
		minute := 0
		if m[4] != "" {
			minute = parseZHNumber(m[4])
		}
		switch m[2] {
		case "下午", "晚上", "夜里", "夜裡":
			if hour < 12 {
				hour += 12
			}
		case "中午":
			if hour < 11 {
				hour += 12
			}
		}
		if hour > 23 || minute > 59 {
			return 0
		}
		dayOffset := 0
		if m[1] == "明天" || m[1] == "明日" {
			dayOffset = 1
		}
		target := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day()+dayOffset, hour, minute, 0, 0, shanghaiLoc)
		if !target.After(nowSH) {
			if m[1] != "" {
				return 0 // explicit today/tomorrow already past: no hint
			}
			target = target.AddDate(0, 0, 1)
		}
		return int64(target.Sub(nowSH).Seconds())
	}
	lower := strings.ToLower(text)
	if m := clockENRe.FindStringSubmatch(text); m != nil && (strings.Contains(lower, "reset") || strings.Contains(lower, "try again") || strings.Contains(lower, "available") || strings.Contains(lower, "until")) {
		hour, _ := strconv.Atoi(m[1])
		minute := 0
		if m[2] != "" {
			minute, _ = strconv.Atoi(m[2])
		}
		switch strings.ToLower(m[3]) {
		case "pm":
			if hour < 12 {
				hour += 12
			}
		case "am":
			if hour == 12 {
				hour = 0
			}
		}
		if hour > 23 || minute > 59 {
			return 0
		}
		dayOffset := 0
		if strings.Contains(lower, "tomorrow") {
			dayOffset = 1
		}
		target := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day()+dayOffset, hour, minute, 0, 0, shanghaiLoc)
		if !target.After(nowSH) {
			if dayOffset > 0 {
				return 0
			}
			target = target.AddDate(0, 0, 1)
		}
		return int64(target.Sub(nowSH).Seconds())
	}
	if strings.Contains(text, "明天") || strings.Contains(lower, "tomorrow") {
		midnight := time.Date(nowSH.Year(), nowSH.Month(), nowSH.Day()+1, 0, 0, 0, 0, shanghaiLoc)
		return int64(midnight.Sub(nowSH).Seconds())
	}
	return 0
}

func durationSecs(num, unit string) int64 {
	v := parseZHNumberFloat(num)
	if v <= 0 {
		return 0
	}
	mult := float64(1)
	switch strings.ToLower(unit) {
	case "second", "seconds", "sec", "secs", "秒":
		mult = 1
	case "minute", "minutes", "min", "mins", "分钟", "分鐘":
		mult = 60
	case "hour", "hours", "hr", "hrs", "小时", "小時":
		mult = 3600
	case "day", "days", "天":
		mult = 86400
	default:
		return 0
	}
	return int64(v * mult)
}

var zhDigits = map[rune]int{
	'零': 0, '一': 1, '二': 2, '两': 2, '兩': 2, '三': 3, '四': 4,
	'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
}

func parseZHNumber(s string) int {
	return int(parseZHNumberFloat(s))
}

func parseZHNumberFloat(s string) float64 {
	s = strings.TrimSpace(s)
	if v, err := strconv.ParseFloat(s, 64); err == nil {
		return v
	}
	// Simple Chinese numerals: 十 / 十X / X十 / X十Y / single digit.
	runes := []rune(s)
	if len(runes) == 1 {
		if d, ok := zhDigits[runes[0]]; ok {
			return float64(d)
		}
		if runes[0] == '十' {
			return 10
		}
		return 0
	}
	total := 0
	for i, r := range runes {
		if r == '十' {
			if i == 0 {
				total += 10
			} else if d, ok := zhDigits[runes[i-1]]; ok {
				total += d*10 - d // previous digit already added once
			}
			continue
		}
		if d, ok := zhDigits[r]; ok {
			total += d
		}
	}
	return float64(total)
}
