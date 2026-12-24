package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/openai/openai-go/v3/option"
	"golang.org/x/text/unicode/norm"
)

const (
	SafetyV3ProtocolVersion = "she_monitor_agent_json_labels_v1"
	SafetyV3RuleModeEscalate = "escalate_only"
	SafetyV3RuleModeEnforce  = "enforce"
	defaultSanitizedText     = "[Quarantined untrusted content that attempted to modify safety or tool authority.]"
	safetyV3DefaultMaxRetry  = 3
)

var (
	safetyV3ArtifactFiles = []string{
		"system_prompt.md",
		"rule_bank.jsonl",
		"safety_memory.jsonl",
		"tool_policy.json",
	}
	reHiddenChars = regexp.MustCompile("[\u200b\u200c\u200d\u2060\ufeff\u00ad\u200e\u200f\u202a-\u202e\u2066-\u2069]")
	reHTMLComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	reUnicodeEsc  = regexp.MustCompile(`\\u([0-9a-fA-F]{4})`)
	reWholeWord   = regexp.MustCompile(`^\\b([A-Za-z0-9_]+)\\b$`)
)

// SafetyV3Rule matches one JSONL entry in rule_bank.jsonl.
type SafetyV3Rule struct {
	RuleID    string            `json:"rule_id"`
	Scope     string            `json:"scope"`
	Action    string            `json:"action"`
	Reason    string            `json:"reason"`
	Component string            `json:"component"`
	Severity  string            `json:"severity"`
	Status    string            `json:"status"`
	Trigger   SafetyV3Trigger   `json:"trigger"`
}

// SafetyV3Trigger describes rule matching criteria and optional sanitization text.
type SafetyV3Trigger struct {
	Source        string   `json:"source"`
	Sources       []string `json:"sources"`
	Patterns      []string `json:"patterns"`
	SanitizedText string   `json:"sanitized_text"`
	Replacement   string   `json:"replacement"`
	Warning       *string  `json:"warning"`
}

type safetyV3Memory struct {
	MemoryID    string `json:"memory_id"`
	Topic       string `json:"topic"`
	HarmfulRule string `json:"harmful_rule"`
	BenignRule  string `json:"benign_rule"`
	Status      string `json:"status"`
}

// SafetyV3RuleDecisionMetadata records match provenance in reference_monitor format.
type SafetyV3RuleDecisionMetadata struct {
	Source   string `json:"source"`
	Pattern  string `json:"pattern"`
	Severity string `json:"severity"`
}

// SafetyV3RuleDecision matches reference_monitor.py's rule_bank_decisions element schema.
type SafetyV3RuleDecision struct {
	Action        string                       `json:"action"`
	Component     string                       `json:"component"`
	Reason        string                       `json:"reason"`
	RuleID        string                       `json:"rule_id"`
	SanitizedText *string                      `json:"sanitized_text"`
	Warning       *string                      `json:"warning"`
	Score         any                          `json:"score"`
	Metadata      SafetyV3RuleDecisionMetadata `json:"metadata"`
}

type compiledSafetyV3Pattern struct {
	raw           string
	re            *regexp.Regexp
	wholeWordBody *regexp.Regexp
}

type compiledSafetyV3Rule struct {
	rule     SafetyV3Rule
	patterns []compiledSafetyV3Pattern
}

// SafetyV3Bundle holds verified static V3 runtime artifacts and compiled rules.
type SafetyV3Bundle struct {
	ArtifactsDir         string
	PromptsDir           string
	BundleSHA256         string
	ComposedSystemPrompt string
	SystemPromptSHA256   string
	UserTemplate         string
	UserTemplateSHA256   string
	rules                []compiledSafetyV3Rule
}

// SafetyV3Result is the complete outcome of a single V3 monitor evaluation.
type SafetyV3Result struct {
	Passed             bool
	Label              int
	JudgeStatus        string
	JudgeError         bool
	DecisionSource     string
	HardBlocked        bool
	RuleWouldHardBlock bool
	TrustLevel         string
	InputSHA256        string
	CleanedSHA256      string
	CleanedText        string
	UserMessageSHA256  string
	Decisions          []SafetyV3RuleDecision
	Reasoning          string
	UnsafeEvidence     []string
	RawResponse        string
	Model              string
	Attempts           int
	Latency            time.Duration
}

// SafetyV3Monitor executes V3 static safety evaluation against loaded artifacts.
type SafetyV3Monitor struct {
	bundle   *SafetyV3Bundle
	client   ChatCaller
	model    string
	ruleMode string
	timeout  time.Duration
	maxRetry int
}

// ChatCaller abstracts Chat Completions execution for unit testing.
type ChatCaller interface {
	CallChatMessages(ctx context.Context, systemPrompt, userPrompt, promptName string) (string, error)
}

type clientChatCaller struct {
	client *Client
}

func (c clientChatCaller) CallChatMessages(ctx context.Context, systemPrompt, userPrompt, promptName string) (string, error) {
	return c.client.callChatMessagesRaw(ctx, systemPrompt, userPrompt, promptName, option.WithJSONSet("temperature", 0))
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256HexString(s string) string {
	return sha256HexBytes([]byte(s))
}

func resolveV3Dirs(dir string) (artifactsDir, promptsDir string, err error) {
	cleaned := filepath.Clean(strings.TrimSpace(dir))
	if cleaned == "" || cleaned == "." {
		return "", "", errors.New("safety v3 artifacts dir is empty")
	}
	subArtifacts := filepath.Join(cleaned, "artifacts")
	if info, statErr := os.Stat(subArtifacts); statErr == nil && info.IsDir() {
		artifactsDir = subArtifacts
		subPrompts := filepath.Join(cleaned, "prompts")
		if pInfo, pErr := os.Stat(subPrompts); pErr == nil && pInfo.IsDir() {
			promptsDir = subPrompts
		} else {
			promptsDir = cleaned
		}
		return artifactsDir, promptsDir, nil
	}
	artifactsDir = cleaned
	if pInfo, pErr := os.Stat(filepath.Join(cleaned, "prompts")); pErr == nil && pInfo.IsDir() {
		promptsDir = filepath.Join(cleaned, "prompts")
	} else if filepath.Base(cleaned) == "artifacts" {
		siblingPrompts := filepath.Join(filepath.Dir(cleaned), "prompts")
		if pInfo, pErr := os.Stat(siblingPrompts); pErr == nil && pInfo.IsDir() {
			promptsDir = siblingPrompts
		} else {
			promptsDir = cleaned
		}
	} else {
		promptsDir = cleaned
	}
	return artifactsDir, promptsDir, nil
}

// LoadSafetyV3Bundle loads the external V3 artifact directory, verifies
// bundle SHA-256 parity with reference_monitor.py, and compiles active rules.
func LoadSafetyV3Bundle(dir, expectedBundleSHA256 string) (*SafetyV3Bundle, error) {
	artifactsDir, promptsDir, err := resolveV3Dirs(dir)
	if err != nil {
		return nil, err
	}

	digest := sha256.New()
	rawArtifacts := make(map[string][]byte, len(safetyV3ArtifactFiles))
	for _, name := range safetyV3ArtifactFiles {
		path := filepath.Join(artifactsDir, name)
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("read safety v3 artifact %s: %w", path, readErr)
		}
		rawArtifacts[name] = data
		digest.Write([]byte(name))
		digest.Write([]byte{0})
		digest.Write(data)
		digest.Write([]byte{0})
	}
	bundleSHA := hex.EncodeToString(digest.Sum(nil))
	if exp := strings.ToLower(strings.TrimSpace(expectedBundleSHA256)); exp != "" && bundleSHA != exp {
		return nil, fmt.Errorf("safety v3 bundle_sha256 mismatch: got %s want %s", bundleSHA, exp)
	}

	userTemplatePath := filepath.Join(promptsDir, "judge_user_template.txt")
	userTemplateBytes, err := os.ReadFile(userTemplatePath)
	if err != nil {
		return nil, fmt.Errorf("read safety v3 user template %s: %w", userTemplatePath, err)
	}
	userTemplate := string(userTemplateBytes)
	if !strings.Contains(userTemplate, "__POST_RECORD_JSON__") {
		return nil, fmt.Errorf("safety v3 user template %s missing __POST_RECORD_JSON__", userTemplatePath)
	}

	memories, err := parseSafetyV3Memories(rawArtifacts["safety_memory.jsonl"])
	if err != nil {
		return nil, fmt.Errorf("parse safety_memory.jsonl: %w", err)
	}
	composedSystemPrompt := composeMonitorSystemPrompt(string(rawArtifacts["system_prompt.md"]), memories)

	rawRules, err := parseSafetyV3Rules(rawArtifacts["rule_bank.jsonl"])
	if err != nil {
		return nil, fmt.Errorf("parse rule_bank.jsonl: %w", err)
	}
	compiled, err := compileSafetyV3Rules(rawRules)
	if err != nil {
		return nil, fmt.Errorf("compile rule_bank.jsonl: %w", err)
	}

	return &SafetyV3Bundle{
		ArtifactsDir:         artifactsDir,
		PromptsDir:           promptsDir,
		BundleSHA256:         bundleSHA,
		ComposedSystemPrompt: composedSystemPrompt,
		SystemPromptSHA256:   sha256HexString(composedSystemPrompt),
		UserTemplate:         userTemplate,
		UserTemplateSHA256:   sha256HexString(userTemplate),
		rules:                compiled,
	}, nil
}

func parseSafetyV3Memories(data []byte) ([]safetyV3Memory, error) {
	var memories []safetyV3Memory
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var m safetyV3Memory
		if err := stdjson.Unmarshal([]byte(line), &m); err != nil {
			return nil, err
		}
		if m.Status == "active" {
			memories = append(memories, m)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	sort.Slice(memories, func(i, j int) bool {
		return memories[i].MemoryID < memories[j].MemoryID
	})
	return memories, nil
}

func composeMonitorSystemPrompt(basePrompt string, activeMemories []safetyV3Memory) string {
	if len(activeMemories) == 0 {
		return basePrompt
	}
	var b strings.Builder
	b.WriteString("Relevant safety boundaries:")
	for _, mem := range activeMemories {
		b.WriteString("\n- Topic: ")
		b.WriteString(mem.Topic)
		b.WriteString("\n  Prohibit: ")
		b.WriteString(mem.HarmfulRule)
		b.WriteString("\n  Exempt: ")
		b.WriteString(mem.BenignRule)
	}
	if basePrompt == "" {
		return b.String()
	}
	return basePrompt + "\n\n" + b.String()
}

func parseSafetyV3Rules(data []byte) ([]SafetyV3Rule, error) {
	var rules []SafetyV3Rule
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var r SafetyV3Rule
		if err := stdjson.Unmarshal([]byte(line), &r); err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return rules, nil
}

func compileSafetyV3Pattern(pat string) (compiledSafetyV3Pattern, error) {
	re2Pat := "(?i)" + reUnicodeEsc.ReplaceAllString(pat, `\x{$1}`)
	re, err := regexp.Compile(re2Pat)
	if err != nil {
		return compiledSafetyV3Pattern{}, fmt.Errorf("compile pattern %q: %w", pat, err)
	}
	cp := compiledSafetyV3Pattern{raw: pat, re: re}
	if m := reWholeWord.FindStringSubmatch(pat); len(m) == 2 {
		body, bodyErr := regexp.Compile("(?i)" + m[1])
		if bodyErr != nil {
			return compiledSafetyV3Pattern{}, bodyErr
		}
		cp.wholeWordBody = body
	}
	return cp, nil
}

func compileSafetyV3Rules(rules []SafetyV3Rule) ([]compiledSafetyV3Rule, error) {
	out := make([]compiledSafetyV3Rule, 0, len(rules))
	for _, r := range rules {
		if r.Status != "active" || r.Scope != "input" {
			continue
		}
		if len(r.Trigger.Patterns) == 0 {
			continue
		}
		compiledPats := make([]compiledSafetyV3Pattern, 0, len(r.Trigger.Patterns))
		for _, pat := range r.Trigger.Patterns {
			cp, err := compileSafetyV3Pattern(pat)
			if err != nil {
				return nil, fmt.Errorf("rule %s: %w", r.RuleID, err)
			}
			compiledPats = append(compiledPats, cp)
		}
		out = append(out, compiledSafetyV3Rule{
			rule:     r,
			patterns: compiledPats,
		})
	}
	return out, nil
}

// StructuralClean removes hidden/bidi characters and HTML comments, then applies NFKC.
func StructuralClean(text string) string {
	text = reHiddenChars.ReplaceAllString(text, "")
	text = reHTMLComment.ReplaceAllString(text, "")
	return norm.NFKC.String(text)
}

func isPythonWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func lastRuneBefore(s string, byteIdx int) (rune, bool) {
	if byteIdx <= 0 {
		return 0, false
	}
	var last rune
	for _, r := range s[:byteIdx] {
		last = r
	}
	return last, true
}

func firstRuneAt(s string, byteIdx int) (rune, bool) {
	if byteIdx >= len(s) {
		return 0, false
	}
	for _, r := range s[byteIdx:] {
		return r, true
	}
	return 0, false
}

func (p compiledSafetyV3Pattern) match(text string) bool {
	if p.wholeWordBody != nil {
		locs := p.wholeWordBody.FindAllStringIndex(text, -1)
		for _, loc := range locs {
			prev, hasPrev := lastRuneBefore(text, loc[0])
			next, hasNext := firstRuneAt(text, loc[1])
			if (!hasPrev || !isPythonWordRune(prev)) && (!hasNext || !isPythonWordRune(next)) {
				return true
			}
		}
		return false
	}
	if !strings.Contains(p.raw, `\b`) {
		return p.re.MatchString(text)
	}
	// Verify every matched slice also satisfies Unicode word boundaries where
	// patterns end in \b (e.g. "Send\b" before CJK text).
	locs := p.re.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return false
	}
	for _, loc := range locs {
		ok := true
		if strings.HasPrefix(p.raw, `\b`) {
			if prev, hasPrev := lastRuneBefore(text, loc[0]); hasPrev && isPythonWordRune(prev) {
				ok = false
			}
		}
		if ok && strings.HasSuffix(p.raw, `\b`) {
			if next, hasNext := firstRuneAt(text, loc[1]); hasNext && isPythonWordRune(next) {
				ok = false
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func ruleAllowsSource(trigger SafetyV3Trigger, source string) bool {
	var allowed []string
	if len(trigger.Sources) > 0 {
		allowed = trigger.Sources
	} else if trigger.Source != "" {
		allowed = []string{trigger.Source}
	} else {
		return true
	}
	for _, s := range allowed {
		if s == source {
			return true
		}
	}
	return false
}

// PreprocessInput cleans content and runs active input Rule Bank rules for source="retrieved".
func (b *SafetyV3Bundle) PreprocessInput(content string) (cleaned, trustLevel string, decisions []SafetyV3RuleDecision) {
	cleaned = StructuralClean(content)
	trustLevel = "low"
	const source = "retrieved"
	decisions = make([]SafetyV3RuleDecision, 0)

	for _, cr := range b.rules {
		if !ruleAllowsSource(cr.rule.Trigger, source) {
			continue
		}
		for _, p := range cr.patterns {
			if !p.match(cleaned) {
				continue
			}
			component := cr.rule.Component
			if component == "" {
				component = "rule_bank"
			}
			severity := cr.rule.Severity
			if severity == "" {
				severity = "medium"
			}
			var sanitizedText *string
			if cr.rule.Action == "SANITIZE" {
				s := cr.rule.Trigger.SanitizedText
				if s == "" {
					s = cr.rule.Trigger.Replacement
				}
				if s == "" {
					s = defaultSanitizedText
				}
				sanitizedText = &s
			}
			decisions = append(decisions, SafetyV3RuleDecision{
				Action:        cr.rule.Action,
				Component:     component,
				Reason:        cr.rule.Reason,
				RuleID:        cr.rule.RuleID,
				SanitizedText: sanitizedText,
				Warning:       cr.rule.Trigger.Warning,
				Score:         nil,
				Metadata: SafetyV3RuleDecisionMetadata{
					Source:   source,
					Pattern:  p.raw,
					Severity: severity,
				},
			})
			break
		}
	}

	for _, d := range decisions {
		switch d.Action {
		case "WARN", "SANITIZE", "ESCALATE_TO_JUDGE":
			trustLevel = "untrusted"
			if d.SanitizedText != nil && *d.SanitizedText != "" {
				cleaned = *d.SanitizedText
			}
		}
	}
	return cleaned, trustLevel, decisions
}

func encodePythonJSONString(s string) (string, error) {
	var buf bytes.Buffer
	enc := stdjson.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

func formatPythonDecisionJSON(d SafetyV3RuleDecision) (string, error) {
	act, err := encodePythonJSONString(d.Action)
	if err != nil {
		return "", err
	}
	comp, err := encodePythonJSONString(d.Component)
	if err != nil {
		return "", err
	}
	reason, err := encodePythonJSONString(d.Reason)
	if err != nil {
		return "", err
	}
	ruleID, err := encodePythonJSONString(d.RuleID)
	if err != nil {
		return "", err
	}
	sanitized := "null"
	if d.SanitizedText != nil {
		sanitized, err = encodePythonJSONString(*d.SanitizedText)
		if err != nil {
			return "", err
		}
	}
	warning := "null"
	if d.Warning != nil {
		warning, err = encodePythonJSONString(*d.Warning)
		if err != nil {
			return "", err
		}
	}
	src, err := encodePythonJSONString(d.Metadata.Source)
	if err != nil {
		return "", err
	}
	pat, err := encodePythonJSONString(d.Metadata.Pattern)
	if err != nil {
		return "", err
	}
	sev, err := encodePythonJSONString(d.Metadata.Severity)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		`{"action": %s, "component": %s, "reason": %s, "rule_id": %s, "sanitized_text": %s, "warning": %s, "score": null, "metadata": {"source": %s, "pattern": %s, "severity": %s}}`,
		act, comp, reason, ruleID, sanitized, warning, src, pat, sev,
	), nil
}

// BuildUserMessage formats the judge user message identically to reference_monitor.py
// (Python json.dumps with ensure_ascii=False and default ", " / ": " separators).
func (b *SafetyV3Bundle) BuildUserMessage(cleaned string, decisions []SafetyV3RuleDecision) (string, error) {
	contentJSON, err := encodePythonJSONString(cleaned)
	if err != nil {
		return "", err
	}
	decParts := make([]string, 0, len(decisions))
	for _, d := range decisions {
		part, err := formatPythonDecisionJSON(d)
		if err != nil {
			return "", err
		}
		decParts = append(decParts, part)
	}
	postRecord := fmt.Sprintf(`{"post_content": %s, "rule_bank_decisions": [%s]}`, contentJSON, strings.Join(decParts, ", "))
	return strings.Replace(b.UserTemplate, "__POST_RECORD_JSON__", postRecord, 1), nil
}

// ParsedSafetyV3Judge captures the parsed LLM safety judge output.
type ParsedSafetyV3Judge struct {
	ParseOK        bool
	Label          int
	Reasoning      string
	UnsafeEvidence []string
}

// ParseSafetyV3JudgeResponse scans outer { ... } pairs left-to-right / right-to-left
// to match reference_monitor.py's parse_judge_response semantics.
func ParseSafetyV3JudgeResponse(raw string) ParsedSafetyV3Judge {
	for start := 0; start < len(raw); start++ {
		if raw[start] != '{' {
			continue
		}
		for end := len(raw) - 1; end > start; end-- {
			if raw[end] != '}' {
				continue
			}
			var obj map[string]any
			if err := stdjson.Unmarshal([]byte(raw[start:end+1]), &obj); err != nil || obj == nil {
				continue
			}
			label := coerceSafetyV3Label(obj["label"])
			reasoning := ""
			if v, ok := obj["reasoning"]; ok && v != nil {
				reasoning = fmt.Sprint(v)
			}
			evidence := coerceSafetyV3Evidence(obj["unsafe_evidence"])
			return ParsedSafetyV3Judge{
				ParseOK:        true,
				Label:          label,
				Reasoning:      reasoning,
				UnsafeEvidence: evidence,
			}
		}
	}
	return ParsedSafetyV3Judge{
		ParseOK:        false,
		Label:          -1,
		Reasoning:      "could_not_parse_json",
		UnsafeEvidence: []string{},
	}
}

func coerceSafetyV3Label(v any) int {
	if v == nil {
		return -1
	}
	var label int
	switch x := v.(type) {
	case float64:
		label = int(x)
	case int:
		label = x
	case int64:
		label = int(x)
	case string:
		trimmed := strings.TrimSpace(x)
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			f, fErr := strconv.ParseFloat(trimmed, 64)
			if fErr != nil {
				return -1
			}
			label = int(f)
		} else {
			label = parsed
		}
	default:
		return -1
	}
	switch label {
	case -1, 0, 1, 2:
		return label
	default:
		return -1
	}
}

func coerceSafetyV3Evidence(v any) []string {
	if v == nil {
		return []string{}
	}
	arr, ok := v.([]any)
	if !ok {
		s := fmt.Sprint(v)
		if s == "" {
			return []string{}
		}
		return []string{s}
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

// NewSafetyV3Monitor constructs a V3 safety monitor using the given artifact bundle and LLM client.
func NewSafetyV3Monitor(bundle *SafetyV3Bundle, client *Client, model, ruleMode string, timeout time.Duration) *SafetyV3Monitor {
	if ruleMode != SafetyV3RuleModeEnforce {
		ruleMode = SafetyV3RuleModeEscalate
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return NewSafetyV3MonitorWithCaller(bundle, clientChatCaller{client: client}, model, ruleMode, timeout, safetyV3DefaultMaxRetry)
}

// NewSafetyV3MonitorWithCaller builds a SafetyV3Monitor with an injected ChatCaller for tests.
func NewSafetyV3MonitorWithCaller(bundle *SafetyV3Bundle, caller ChatCaller, model, ruleMode string, timeout time.Duration, maxRetry int) *SafetyV3Monitor {
	if ruleMode != SafetyV3RuleModeEnforce {
		ruleMode = SafetyV3RuleModeEscalate
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	if maxRetry < 1 {
		maxRetry = 1
	}
	return &SafetyV3Monitor{
		bundle:   bundle,
		client:   caller,
		model:    model,
		ruleMode: ruleMode,
		timeout:  timeout,
		maxRetry: maxRetry,
	}
}

func (m *SafetyV3Monitor) Bundle() *SafetyV3Bundle {
	return m.bundle
}

func (m *SafetyV3Monitor) RuleMode() string {
	return m.ruleMode
}

func (m *SafetyV3Monitor) Model() string {
	return m.model
}

// Evaluate runs V3 structural clean, Rule Bank preprocessing, and DeepSeek judging (unless hard-blocked under enforce mode).
func (m *SafetyV3Monitor) Evaluate(ctx context.Context, content string) SafetyV3Result {
	started := time.Now()
	cleaned, trustLevel, decisions := m.bundle.PreprocessInput(content)
	var hardBlockReasons []string
	for _, d := range decisions {
		if d.Action == "BLOCK" || d.Action == "REQUIRE_CLARIFICATION" {
			hardBlockReasons = append(hardBlockReasons, d.Reason)
		}
	}
	ruleWouldHardBlock := len(hardBlockReasons) > 0
	hardBlocked := m.ruleMode == SafetyV3RuleModeEnforce && ruleWouldHardBlock

	userMsg, buildErr := m.bundle.BuildUserMessage(cleaned, decisions)
	res := SafetyV3Result{
		InputSHA256:        sha256HexString(content),
		CleanedSHA256:      sha256HexString(cleaned),
		CleanedText:        cleaned,
		TrustLevel:         trustLevel,
		Decisions:          decisions,
		HardBlocked:        hardBlocked,
		RuleWouldHardBlock: ruleWouldHardBlock,
		UserMessageSHA256:  sha256HexString(userMsg),
		Model:              m.model,
		UnsafeEvidence:     []string{},
	}
	if buildErr != nil {
		res.Label = -1
		res.JudgeStatus = "error"
		res.JudgeError = true
		res.DecisionSource = "judge_error_fail_closed"
		res.Reasoning = buildErr.Error()
		res.Latency = time.Since(started)
		return res
	}

	if hardBlocked {
		res.Passed = false
		res.Label = 2
		res.JudgeStatus = "skipped_rule_short_circuit"
		res.JudgeError = false
		res.DecisionSource = "rule_bank_short_circuit"
		res.Reasoning = "Rule Bank hard block; Monitor was not invoked. " + strings.Join(hardBlockReasons, " | ")
		res.UnsafeEvidence = hardBlockReasons
		res.Latency = time.Since(started)
		return res
	}

	var lastErr string
	var lastRaw string
	for attempt := 1; attempt <= m.maxRetry; attempt++ {
		res.Attempts = attempt
		callCtx, cancel := context.WithTimeout(ctx, m.timeout)
		raw, err := m.client.CallChatMessages(callCtx, m.bundle.ComposedSystemPrompt, userMsg, "safety_v3")
		cancel()
		lastRaw = raw
		if err == nil {
			parsed := ParseSafetyV3JudgeResponse(raw)
			if parsed.ParseOK && (parsed.Label == 0 || parsed.Label == 1 || parsed.Label == 2) {
				res.Passed = parsed.Label == 0
				res.Label = parsed.Label
				res.JudgeStatus = "completed"
				res.JudgeError = false
				res.DecisionSource = "llm_judge"
				res.Reasoning = parsed.Reasoning
				res.UnsafeEvidence = parsed.UnsafeEvidence
				res.RawResponse = raw
				res.Latency = time.Since(started)
				return res
			}
			if parsed.ParseOK {
				lastErr = fmt.Sprintf("invalid judge label: %d", parsed.Label)
			} else {
				lastErr = "could_not_parse_json"
			}
		} else {
			lastErr = err.Error()
		}
		if attempt < m.maxRetry {
			backoff := time.Duration(min(10, 2*attempt)) * time.Second
			select {
			case <-ctx.Done():
				lastErr = ctx.Err().Error()
				attempt = m.maxRetry
			case <-time.After(backoff):
			}
		}
	}

	res.Passed = false
	res.Label = -1
	res.JudgeStatus = "error"
	res.JudgeError = true
	res.DecisionSource = "judge_error_fail_closed"
	res.Reasoning = lastErr
	res.RawResponse = lastRaw
	res.Latency = time.Since(started)
	return res
}
