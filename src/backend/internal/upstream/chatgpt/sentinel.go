package chatgpt

import (
	"bytes"
	"context"
	"crypto/sha3"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/imroc/req/v3"

	"chatgpt2api/internal/database"
)

const defaultPowScript = "https://chatgpt.com/backend-api/sentinel/sdk.js"

var (
	processStart    = time.Now()
	scriptSrcRe     = regexp.MustCompile(`(?i)<script[^>]+src=["']([^"']+)["']`)
	dataBuildPathRe = regexp.MustCompile(`c/[^/]*/_`)
	htmlDataBuildRe = regexp.MustCompile(`(?i)<html[^>]*data-build=["']([^"']+)["']`)
	powCores        = []int{8, 16, 24, 32}
	powResolutions  = [][2]int{{1920, 1080}, {1440, 900}, {2560, 1440}, {3840, 2160}}
	powNavigator    = []string{
		"registerProtocolHandler−function registerProtocolHandler() { [native code] }",
		"storage−[object StorageManager]",
		"locks−[object LockManager]",
		"appCodeName−Mozilla",
		"permissions−[object Permissions]",
		"share−function share() { [native code] }",
		"webdriver−false",
		"managed−[object NavigatorManagedData]",
		"canShare−function canShare() { [native code] }",
		"vendor−Google Inc.",
		"mediaDevices−[object MediaDevices]",
		"vibrate−function vibrate() { [native code] }",
		"storageBuckets−[object StorageBucketManager]",
		"mediaCapabilities−[object MediaCapabilities]",
		"cookieEnabled−true",
		"virtualKeyboard−[object VirtualKeyboard]",
		"product−Gecko",
		"presentation−[object Presentation]",
		"onLine−true",
		"mimeTypes−[object MimeTypeArray]",
		"credentials−[object CredentialsContainer]",
		"serviceWorker−[object ServiceWorkerContainer]",
		"keyboard−[object Keyboard]",
		"gpu−[object GPU]",
		"doNotTrack",
		"serial−[object Serial]",
		"pdfViewerEnabled−true",
		"language−zh-CN",
		"geolocation−[object Geolocation]",
		"userAgentData−[object NavigatorUAData]",
		"getUserMedia−function getUserMedia() { [native code] }",
		"sendBeacon−function sendBeacon() { [native code] }",
		"hardwareConcurrency−32",
		"windowControlsOverlay−[object WindowControlsOverlay]",
	}
	powWindowKeys = []string{
		"0", "window", "self", "document", "name", "location", "customElements",
		"history", "navigation", "innerWidth", "innerHeight", "scrollX", "scrollY",
		"visualViewport", "screenX", "screenY", "outerWidth", "outerHeight",
		"devicePixelRatio", "screen", "chrome", "navigator", "onresize", "performance",
		"crypto", "indexedDB", "sessionStorage", "localStorage", "scheduler", "alert",
		"atob", "btoa", "fetch", "matchMedia", "postMessage", "queueMicrotask",
		"requestAnimationFrame", "setInterval", "setTimeout", "caches", "__NEXT_DATA__",
		"__BUILD_MANIFEST", "__NEXT_PRELOADREADY",
	}
	powDocumentKeys = []string{"__reactContainer$fzelfjyxej8", "_reactListening5dehydibo78", "location"}
)

type chatRequirements struct {
	Token          string
	ProofToken     string
	TurnstileToken string
	SOToken        string
}

func parsePowResources(html string) ([]string, string) {
	matches := scriptSrcRe.FindAllStringSubmatch(html, -1)
	sources := make([]string, 0, len(matches))
	dataBuild := ""
	for _, match := range matches {
		if len(match) < 2 {
			continue
		}
		src := strings.TrimSpace(match[1])
		if src == "" {
			continue
		}
		sources = append(sources, src)
		if dataBuild == "" {
			dataBuild = dataBuildPathRe.FindString(src)
		}
	}
	if len(sources) == 0 {
		sources = []string{defaultPowScript}
	}
	if dataBuild == "" {
		if match := htmlDataBuildRe.FindStringSubmatch(html); len(match) > 1 {
			dataBuild = strings.TrimSpace(match[1])
		}
	}
	return sources, dataBuild
}

func legacyPowTime() string {
	zone := time.FixedZone("GMT-0500", -5*60*60)
	return time.Now().In(zone).Format("Mon Jan 02 2006 15:04:05") + " GMT-0500 (Eastern Standard Time)"
}

func buildPowConfig(userAgent string, scriptSources []string, dataBuild string) []any {
	resolution := powResolutions[rand.Intn(len(powResolutions))]
	scriptSource := defaultPowScript
	if len(scriptSources) > 0 {
		scriptSource = scriptSources[rand.Intn(len(scriptSources))]
	}
	perfMs := float64(time.Since(processStart).Microseconds()) / 1000.0
	return []any{
		resolution[0] + resolution[1],
		legacyPowTime(),
		4294705152,
		1,
		userAgent,
		scriptSource,
		dataBuild,
		"en-US",
		"en-US,es-US,en,es",
		rand.Float64(),
		powNavigator[rand.Intn(len(powNavigator))],
		powDocumentKeys[rand.Intn(len(powDocumentKeys))],
		powWindowKeys[rand.Intn(len(powWindowKeys))],
		perfMs,
		uuid.NewString(),
		"",
		powCores[rand.Intn(len(powCores))],
		float64(time.Now().UnixMilli()) - perfMs,
		0, 0, 0, 0, 0, 0, 0,
	}
}

func compactJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

func buildLegacyRequirementsToken(userAgent string, scriptSources []string, dataBuild string) string {
	config := buildPowConfig(userAgent, scriptSources, dataBuild)
	return "gAAAAAC" + base64.StdEncoding.EncodeToString(compactJSON(config))
}

func buildProofToken(seed, difficulty, userAgent string, scriptSources []string, dataBuild string) (string, error) {
	target, err := hex.DecodeString(strings.TrimSpace(difficulty))
	if err != nil || len(target) == 0 {
		return "", fmt.Errorf("invalid proof difficulty %q", difficulty)
	}
	config := buildPowConfig(userAgent, scriptSources, dataBuild)
	part1JSON := compactJSON(config[:3])
	part2JSON := compactJSON(config[4:9])
	part3JSON := compactJSON(config[10:])
	static1 := append(append([]byte{}, part1JSON[:len(part1JSON)-1]...), ',')
	static2 := append(append([]byte{','}, part2JSON[1:len(part2JSON)-1]...), ',')
	static3 := append([]byte{','}, part3JSON[1:]...)
	seedBytes := []byte(seed)
	diffLen := len(target)
	if diffLen > 64 {
		diffLen = 64
	}
	for attempt := 0; attempt < 500000; attempt++ {
		var buf bytes.Buffer
		buf.Write(static1)
		buf.WriteString(strconv.Itoa(attempt))
		buf.Write(static2)
		buf.WriteString(strconv.Itoa(attempt >> 1))
		buf.Write(static3)
		encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
		hashInput := make([]byte, 0, len(seedBytes)+len(encoded))
		hashInput = append(hashInput, seedBytes...)
		hashInput = append(hashInput, encoded...)
		digest := sha3.Sum512(hashInput)
		if bytes.Compare(digest[:diffLen], target) <= 0 {
			return "gAAAAAB" + encoded, nil
		}
	}
	return "", fmt.Errorf("failed to solve proof token: difficulty=%s", difficulty)
}

func cloneHeaders(base map[string]string) map[string]string {
	out := make(map[string]string, len(base)+4)
	for k, v := range base {
		out[k] = v
	}
	return out
}

func setTargetHeaders(headers map[string]string, path string) {
	headers["X-OpenAI-Target-Path"] = path
	headers["X-OpenAI-Target-Route"] = path
}

func (c *Client) getChatRequirements(ctx context.Context, cli *req.Client, acc database.UpstreamAccount, baseHeaders map[string]string) (chatRequirements, error) {
	headers := cloneHeaders(baseHeaders)
	userAgent := strings.TrimSpace(headers["User-Agent"])
	if userAgent == "" {
		userAgent = strings.TrimSpace(baseHeaders["User-Agent"])
	}
	origin := strings.TrimSuffix(c.baseURL, "/backend-api")
	scriptSources := []string{defaultPowScript}
	dataBuild := ""

	bootHeaders := map[string]string{
		"User-Agent":      userAgent,
		"Accept":          "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8",
		"Accept-Language": "zh-CN,zh;q=0.9,en;q=0.8",
	}
	if bootResp, err := cli.R().SetContext(ctx).SetHeaders(bootHeaders).Get(origin + "/"); err == nil && bootResp.StatusCode >= 200 && bootResp.StatusCode < 400 {
		if parsedSources, parsedBuild := parsePowResources(bootResp.String()); len(parsedSources) > 0 {
			scriptSources = parsedSources
			dataBuild = parsedBuild
		}
	}

	preparePath := "/backend-api/sentinel/chat-requirements/prepare"
	prepareHeaders := cloneHeaders(headers)
	prepareHeaders["Content-Type"] = "application/json"
	prepareHeaders["Accept"] = "application/json"
	setTargetHeaders(prepareHeaders, preparePath)
	prepareResp, err := cli.R().SetContext(ctx).
		SetHeaders(prepareHeaders).
		SetBody(map[string]string{"p": buildLegacyRequirementsToken(userAgent, scriptSources, dataBuild)}).
		Post(c.baseURL + "/sentinel/chat-requirements/prepare")
	if err != nil {
		return chatRequirements{}, fmt.Errorf("chat requirements prepare failed: %w", err)
	}
	if prepareResp.StatusCode >= 400 {
		return chatRequirements{}, newUpstreamErrorWithHeaders(prepareResp.StatusCode, prepareResp.Bytes(), prepareResp.Header)
	}
	var prepare struct {
		PrepareToken string `json:"prepare_token"`
		Proof        struct {
			Required   bool   `json:"required"`
			Seed       string `json:"seed"`
			Difficulty string `json:"difficulty"`
		} `json:"proofofwork"`
		Arkose struct {
			Required bool `json:"required"`
		} `json:"arkose"`
	}
	if err := json.Unmarshal(prepareResp.Bytes(), &prepare); err != nil {
		return chatRequirements{}, fmt.Errorf("chat requirements prepare response invalid: %w", err)
	}
	if prepare.Arkose.Required {
		return chatRequirements{}, errors.New("chat requirements requires arkose token, which is not implemented")
	}

	proofToken := ""
	if prepare.Proof.Required {
		proofToken, err = buildProofToken(prepare.Proof.Seed, prepare.Proof.Difficulty, userAgent, scriptSources, dataBuild)
		if err != nil {
			return chatRequirements{}, err
		}
	}
	turnstileToken := ""

	finalizePath := "/backend-api/sentinel/chat-requirements/finalize"
	finalizeHeaders := cloneHeaders(headers)
	finalizeHeaders["Content-Type"] = "application/json"
	finalizeHeaders["Accept"] = "application/json"
	setTargetHeaders(finalizeHeaders, finalizePath)
	finalizeResp, err := cli.R().SetContext(ctx).
		SetHeaders(finalizeHeaders).
		SetBody(map[string]string{
			"prepare_token":   prepare.PrepareToken,
			"proof_token":     proofToken,
			"turnstile_token": turnstileToken,
		}).
		Post(c.baseURL + "/sentinel/chat-requirements/finalize")
	if err != nil {
		return chatRequirements{}, fmt.Errorf("chat requirements finalize failed: %w", err)
	}
	if finalizeResp.StatusCode >= 400 {
		return chatRequirements{}, newUpstreamErrorWithHeaders(finalizeResp.StatusCode, finalizeResp.Bytes(), finalizeResp.Header)
	}
	var finalize struct {
		Token   string `json:"token"`
		SOToken string `json:"so_token"`
	}
	if err := json.Unmarshal(finalizeResp.Bytes(), &finalize); err != nil {
		return chatRequirements{}, fmt.Errorf("chat requirements finalize response invalid: %w", err)
	}
	if strings.TrimSpace(finalize.Token) == "" {
		return chatRequirements{}, fmt.Errorf("missing chat requirements token: %s", strings.TrimSpace(finalizeResp.String()))
	}
	return chatRequirements{
		Token:          finalize.Token,
		ProofToken:     proofToken,
		TurnstileToken: turnstileToken,
		SOToken:        finalize.SOToken,
	}, nil
}

func applyChatRequirements(headers map[string]string, requirements chatRequirements) {
	if requirements.Token != "" {
		headers["OpenAI-Sentinel-Chat-Requirements-Token"] = requirements.Token
	}
	if requirements.ProofToken != "" {
		headers["OpenAI-Sentinel-Proof-Token"] = requirements.ProofToken
	}
	if requirements.TurnstileToken != "" {
		headers["OpenAI-Sentinel-Turnstile-Token"] = requirements.TurnstileToken
	}
	if requirements.SOToken != "" {
		headers["OpenAI-Sentinel-SO-Token"] = requirements.SOToken
	}
}
