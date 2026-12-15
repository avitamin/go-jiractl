package changeauth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/avitamin/go-jiractl/internal/config"
	"github.com/avitamin/go-jiractl/internal/domain"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/crypto/ssh"
)

const policyPath = "/etc/jiractl/write-policy.toml"

type Policy struct {
	PlanTTL          time.Duration
	sites            []sitePolicy
	privateKeyPath   string
	trustedPublicKey ed25519.PublicKey
	trustedKeyDigest [sha256.Size]byte
	openTerminal     func(context.Context) (approvalTerminal, error)
	readPrivateKey   func(string) ([]byte, error)
}

type Site struct {
	BaseURL string
	PATEnv  string
	CAPEM   []byte

	policy *sitePolicy
}

type Rule struct {
	TakeWork               bool
	IssueTypeIDs           []string
	Risk                   string
	Handoff                bool
	HandoffMode            string
	RequireMergeRequestURL bool
}

type sitePolicy struct {
	baseURL  string
	patEnv   string
	caPEM    []byte
	projects []projectPolicy
}

type projectPolicy struct {
	id    string
	rules []rulePolicy
}

type rulePolicy struct {
	takeWork               bool
	issueTypeIDs           []string
	operation              string
	from                   string
	transition             string
	to                     string
	risk                   string
	handoff                bool
	handoffMode            string
	requireMergeRequestURL bool
}

type policyFile struct {
	Version        int            `toml:"version"`
	PlanTTLSeconds int64          `toml:"plan_ttl_seconds"`
	Approval       approvalConfig `toml:"approval"`
	Sites          []siteConfig   `toml:"sites"`
}

type approvalConfig struct {
	PrivateKeyPath   string `toml:"private_key_path"`
	TrustedPublicKey string `toml:"trusted_public_key"`
}

type siteConfig struct {
	BaseURL  string          `toml:"base_url"`
	PATEnv   string          `toml:"pat_env"`
	CABundle string          `toml:"ca_bundle"`
	Projects []projectConfig `toml:"projects"`
}

type projectConfig struct {
	ID    string       `toml:"id"`
	Rules []ruleConfig `toml:"rules"`
}

type ruleConfig struct {
	TakeWork               bool     `toml:"take_work"`
	IssueTypeIDs           []string `toml:"issue_type_ids"`
	Operation              string   `toml:"operation"`
	FromStatusID           string   `toml:"from_status_id"`
	TransitionID           string   `toml:"transition_id"`
	ToStatusID             string   `toml:"to_status_id"`
	Risk                   string   `toml:"risk"`
	Handoff                bool     `toml:"handoff"`
	HandoffMode            string   `toml:"handoff_mode"`
	RequireMergeRequestURL bool     `toml:"require_merge_request_url"`
}

type secureLoader interface {
	ReadRootFile(string) ([]byte, error)
	SystemCAPEM() ([]byte, error)
}

type osSecureLoader struct{}

func Load() (*Policy, error) {
	return load(policyPath, osSecureLoader{})
}

func load(path string, files secureLoader) (*Policy, error) {
	raw, err := files.ReadRootFile(path)
	if err != nil {
		return nil, denied("write policy is unavailable")
	}

	cfg := policyFile{PlanTTLSeconds: 900}
	dec := toml.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, denied("write policy is invalid")
	}
	if cfg.Version != 1 || len(cfg.Sites) == 0 {
		return nil, denied("write policy is invalid")
	}
	if cfg.PlanTTLSeconds <= 0 || cfg.PlanTTLSeconds > math.MaxInt64/int64(time.Second) {
		return nil, denied("write policy plan_ttl_seconds must be a positive duration")
	}

	p := &Policy{
		PlanTTL:        time.Duration(cfg.PlanTTLSeconds) * time.Second,
		openTerminal:   openTTY,
		readPrivateKey: readPrivateKey,
	}
	medium := false
	seenSites := make(map[string]struct{}, len(cfg.Sites))
	for _, configuredSite := range cfg.Sites {
		if err := validateBaseURL(configuredSite.BaseURL); err != nil || configuredSite.PATEnv == "" || len(configuredSite.Projects) == 0 {
			return nil, denied("write policy is invalid")
		}
		baseURL := config.CanonicalBaseURL(configuredSite.BaseURL)
		if _, duplicate := seenSites[baseURL]; duplicate {
			return nil, denied("write policy is ambiguous")
		}
		seenSites[baseURL] = struct{}{}

		s := sitePolicy{baseURL: baseURL, patEnv: configuredSite.PATEnv}
		if configuredSite.CABundle != "" {
			if !filepath.IsAbs(configuredSite.CABundle) {
				return nil, denied("write policy CA bundle path is unsafe")
			}
			pem, err := files.ReadRootFile(configuredSite.CABundle)
			if err != nil || !validCAPEM(pem) {
				return nil, denied("write policy CA bundle is unavailable")
			}
			s.caPEM = append([]byte(nil), pem...)
		} else {
			pem, err := files.SystemCAPEM()
			if err != nil || !validCAPEM(pem) {
				return nil, denied("trusted system CA bundle is unavailable")
			}
			s.caPEM = append([]byte(nil), pem...)
		}

		seenProjects := make(map[string]struct{}, len(configuredSite.Projects))
		for _, configuredProject := range configuredSite.Projects {
			if configuredProject.ID == "" || len(configuredProject.Rules) == 0 {
				return nil, denied("write policy is invalid")
			}
			if _, duplicate := seenProjects[configuredProject.ID]; duplicate {
				return nil, denied("write policy is ambiguous")
			}
			seenProjects[configuredProject.ID] = struct{}{}
			project := projectPolicy{id: configuredProject.ID}
			seenRules := make(map[string]struct{}, len(configuredProject.Rules))
			for _, configuredRule := range configuredProject.Rules {
				rule, err := validatedRule(configuredRule)
				if err != nil {
					return nil, err
				}
				identity := strings.Join([]string{rule.operation, rule.from, rule.transition, rule.to}, "\x00")
				if _, duplicate := seenRules[identity]; duplicate {
					return nil, denied("write policy is ambiguous")
				}
				seenRules[identity] = struct{}{}
				medium = medium || rule.risk == "medium"
				project.rules = append(project.rules, rule)
			}
			for _, rule := range project.rules {
				if rule.handoffMode != "comment_first" {
					continue
				}
				permitted := false
				for _, candidate := range project.rules {
					permitted = permitted || candidate.operation == "comment.add"
				}
				if !permitted {
					return nil, denied("comment_first handoff requires comment.add permission for the same project")
				}
			}
			s.projects = append(s.projects, project)
		}
		p.sites = append(p.sites, s)
	}

	if medium || cfg.Approval != (approvalConfig{}) {
		if !filepath.IsAbs(cfg.Approval.PrivateKeyPath) {
			return nil, denied("medium-risk approval key path is unsafe")
		}
		publicKey, err := parseEd25519PublicKey(cfg.Approval.TrustedPublicKey)
		if err != nil {
			return nil, denied("medium-risk trusted key is invalid")
		}
		p.privateKeyPath = cfg.Approval.PrivateKeyPath
		p.trustedPublicKey = publicKey
		p.trustedKeyDigest = sha256.Sum256(publicKey)
	}
	return p, nil
}

func (p *Policy) Site(baseURL string) (Site, error) {
	if p == nil {
		return Site{}, denied("write policy is unavailable")
	}
	baseURL = config.CanonicalBaseURL(baseURL)
	var match *sitePolicy
	for i := range p.sites {
		if p.sites[i].baseURL == baseURL {
			if match != nil {
				return Site{}, denied("write policy is ambiguous")
			}
			match = &p.sites[i]
		}
	}
	if match == nil {
		return Site{}, denied("Jira site is not allowed by write policy")
	}
	return Site{
		BaseURL: match.baseURL,
		PATEnv:  match.patEnv,
		CAPEM:   append([]byte(nil), match.caPEM...),
		policy:  match,
	}, nil
}

func (s Site) Rule(projectID, operation, from, transition, to string) (Rule, error) {
	if s.policy == nil {
		return Rule{}, denied("write policy site is unavailable")
	}
	var match *rulePolicy
	for i := range s.policy.projects {
		project := &s.policy.projects[i]
		if project.id != projectID {
			continue
		}
		for j := range project.rules {
			rule := &project.rules[j]
			if rule.operation == operation && rule.from == from && rule.transition == transition && rule.to == to {
				if match != nil {
					return Rule{}, denied("write policy rule is ambiguous")
				}
				match = rule
			}
		}
	}
	if match == nil {
		return Rule{}, denied("operation is not allowed by write policy")
	}
	return Rule{TakeWork: match.takeWork, IssueTypeIDs: slices.Clone(match.issueTypeIDs), Risk: match.risk, Handoff: match.handoff, HandoffMode: match.handoffMode, RequireMergeRequestURL: match.requireMergeRequestURL}, nil
}

func validatedRule(cfg ruleConfig) (rulePolicy, error) {
	rule := rulePolicy{
		takeWork: cfg.TakeWork, issueTypeIDs: slices.Clone(cfg.IssueTypeIDs),
		operation: cfg.Operation, from: cfg.FromStatusID, transition: cfg.TransitionID,
		to: cfg.ToStatusID, risk: cfg.Risk, handoff: cfg.Handoff, handoffMode: cfg.HandoffMode, requireMergeRequestURL: cfg.RequireMergeRequestURL,
	}
	if rule.handoffMode != "" && (!rule.handoff || rule.operation != "issue.transition") {
		return rulePolicy{}, denied("handoff_mode requires a handoff transition")
	}
	if rule.handoffMode == "inline" {
		rule.handoffMode = ""
	}
	if rule.risk != "low" && rule.risk != "medium" {
		return rulePolicy{}, denied("write policy risk is invalid")
	}
	if rule.operation != "issue.transition" && (rule.requireMergeRequestURL || rule.takeWork || cfg.IssueTypeIDs != nil) {
		return rulePolicy{}, denied("workflow options require an issue transition")
	}
	if rule.takeWork && len(rule.issueTypeIDs) == 0 {
		return rulePolicy{}, denied("take_work requires a nonempty issue_type_ids scope")
	}
	if rule.takeWork && (rule.requireMergeRequestURL || rule.handoff) {
		return rulePolicy{}, denied("a start-work rule cannot also request review or QA")
	}
	if rule.handoffMode != "" && rule.handoffMode != "comment_first" {
		return rulePolicy{}, denied("write policy handoff_mode is invalid")
	}
	if rule.handoffMode == "comment_first" && (!rule.handoff || rule.risk != "medium" || rule.operation != "issue.transition") {
		return rulePolicy{}, denied("comment_first requires a medium-risk handoff transition")
	}
	if cfg.IssueTypeIDs != nil {
		if len(cfg.IssueTypeIDs) == 0 {
			return rulePolicy{}, denied("issue_type_ids must contain a Jira issue type ID")
		}
		slices.Sort(rule.issueTypeIDs)
		for i, id := range rule.issueTypeIDs {
			if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id || (i > 0 && rule.issueTypeIDs[i-1] == id) {
				return rulePolicy{}, denied("issue_type_ids contains an invalid or duplicate ID")
			}
		}
	}
	switch rule.operation {
	case "comment.add", "issue.update":
		if rule.from != "" || rule.transition != "" || rule.to != "" || rule.handoff {
			return rulePolicy{}, denied("write policy graph is invalid")
		}
	case "issue.transition":
		if rule.from == "" || rule.transition == "" || rule.to == "" {
			return rulePolicy{}, denied("write policy graph is incomplete")
		}
	default:
		return rulePolicy{}, denied("write policy operation is invalid")
	}
	return rule, nil
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("unsafe URL")
	}
	return nil
}

func validCAPEM(value []byte) bool {
	pool := x509.NewCertPool()
	return pool.AppendCertsFromPEM(value)
}

func parseEd25519PublicKey(value string) (ed25519.PublicKey, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(value)))
	if err != nil {
		return nil, err
	}
	cryptoKey, ok := key.(ssh.CryptoPublicKey)
	if !ok {
		return nil, errors.New("not a crypto public key")
	}
	publicKey, ok := cryptoKey.CryptoPublicKey().(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("not an Ed25519 public key")
	}
	return append(ed25519.PublicKey(nil), publicKey...), nil
}

func (loader osSecureLoader) SystemCAPEM() ([]byte, error) {
	// Use fixed OS trust-store paths so SSL_CERT_FILE, SSL_CERT_DIR and other
	// environment variables cannot redirect write traffic trust.
	paths := []string{
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/ssl/ca-bundle.pem",
		"/etc/pki/tls/cacert.pem",
	}
	for _, path := range paths {
		pem, err := loader.ReadRootFile(path)
		if err == nil && len(bytes.TrimSpace(pem)) > 0 {
			return pem, nil
		}
	}
	return nil, errors.New("system CA bundle not found")
}

type approvalToken struct {
	Version       int    `json:"version"`
	Risk          string `json:"risk"`
	MessageSHA256 string `json:"message_sha256"`
	KeySHA256     string `json:"key_sha256,omitempty"`
	Signature     string `json:"signature,omitempty"`
}

func (p *Policy) Approve(ctx context.Context, risk string, message, preview []byte) ([]byte, error) {
	if p == nil || p.openTerminal == nil || (risk != "low" && risk != "medium") {
		return nil, denied("approval risk is not allowed")
	}
	if err := domain.ContextError(ctx.Err()); err != nil {
		return nil, err
	}
	if risk == "medium" && (len(p.trustedPublicKey) != ed25519.PublicKeySize || p.privateKeyPath == "") {
		return nil, denied("medium-risk approval key is unavailable")
	}
	terminal, err := p.openTerminal(ctx)
	if err != nil {
		return nil, approvalInputError(ctx, "approval terminal is unavailable")
	}
	defer terminal.Close()
	if err := terminal.WriteString("Approval message:\n" + safeDisplay(message) + "\nFull preview:\n" + safeDisplay(preview) + "\n"); err != nil {
		return nil, approvalInputError(ctx, "approval review could not be displayed")
	}
	answer, err := terminal.ReadLine("Type yes to approve: ")
	if err != nil || answer != "yes" {
		return nil, approvalInputError(ctx, "approval was not confirmed")
	}

	digest := sha256.Sum256(message)
	token := approvalToken{Version: 1, Risk: risk, MessageSHA256: base64.RawURLEncoding.EncodeToString(digest[:])}
	if risk == "medium" {
		if len(p.trustedPublicKey) != ed25519.PublicKeySize || p.privateKeyPath == "" {
			return nil, denied("medium-risk approval key is unavailable")
		}
		passphrase, err := terminal.ReadPassword("Key passphrase: ")
		if err != nil {
			return nil, approvalInputError(ctx, "medium-risk approval phrase could not be read")
		}
		defer clear(passphrase)
		if len(passphrase) == 0 || p.readPrivateKey == nil {
			return nil, denied("medium-risk approval phrase or key is unavailable")
		}
		privateKeyPEM, err := p.readPrivateKey(p.privateKeyPath)
		if err != nil {
			return nil, denied("medium-risk approval key is unavailable")
		}
		defer clear(privateKeyPEM)
		if _, err := ssh.ParseRawPrivateKey(privateKeyPEM); err == nil {
			return nil, denied("medium-risk approval key must be encrypted")
		}
		rawKey, err := ssh.ParseRawPrivateKeyWithPassphrase(privateKeyPEM, passphrase)
		if err != nil {
			return nil, denied("medium-risk approval phrase or key is invalid")
		}
		privateKey, ok := rawKey.(*ed25519.PrivateKey)
		if !ok {
			if value, valueOK := rawKey.(ed25519.PrivateKey); valueOK {
				privateKey = &value
			} else {
				return nil, denied("medium-risk approval key is not Ed25519")
			}
		}
		defer clear(*privateKey)
		if subtle.ConstantTimeCompare((*privateKey).Public().(ed25519.PublicKey), p.trustedPublicKey) != 1 {
			return nil, denied("medium-risk approval key does not match policy")
		}
		payload := signingPayload(risk, digest)
		signature := ed25519.Sign(*privateKey, payload)
		token.KeySHA256 = base64.RawURLEncoding.EncodeToString(p.trustedKeyDigest[:])
		token.Signature = base64.RawURLEncoding.EncodeToString(signature)
	}
	if err := domain.ContextError(ctx.Err()); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(token)
	if err != nil {
		return nil, denied("approval could not be encoded")
	}
	return encoded, nil
}

func (p *Policy) Verify(risk string, message, approval []byte) error {
	if p == nil || (risk != "low" && risk != "medium") {
		return denied("approval risk is not allowed")
	}
	var token approvalToken
	dec := json.NewDecoder(bytes.NewReader(approval))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&token); err != nil {
		return denied("approval is invalid")
	}
	if err := ensureJSONEOF(dec); err != nil {
		return denied("approval is invalid")
	}
	canonical, err := json.Marshal(token)
	if err != nil || !bytes.Equal(canonical, approval) {
		return denied("approval is invalid")
	}
	digest := sha256.Sum256(message)
	wantDigest := base64.RawURLEncoding.EncodeToString(digest[:])
	if token.Version != 1 || token.Risk != risk || token.MessageSHA256 != wantDigest {
		return denied("approval does not match the change")
	}
	if risk == "low" {
		if token.KeySHA256 != "" || token.Signature != "" {
			return denied("approval is invalid")
		}
		return nil
	}
	if len(p.trustedPublicKey) != ed25519.PublicKeySize {
		return denied("medium-risk trusted key is unavailable")
	}
	wantKey := base64.RawURLEncoding.EncodeToString(p.trustedKeyDigest[:])
	if token.KeySHA256 != wantKey {
		return denied("approval key does not match policy")
	}
	signature, err := base64.RawURLEncoding.DecodeString(token.Signature)
	if err != nil || !ed25519.Verify(p.trustedPublicKey, signingPayload(risk, digest), signature) {
		return denied("approval signature is invalid")
	}
	return nil
}

func signingPayload(risk string, digest [sha256.Size]byte) []byte {
	return []byte("jiractl-approval-v1\x00" + risk + "\x00" + base64.RawURLEncoding.EncodeToString(digest[:]))
}

func safeDisplay(value []byte) string {
	var out strings.Builder
	out.WriteString("| ")
	for len(value) > 0 {
		if value[0] == '\n' {
			out.WriteString("\n| ")
			value = value[1:]
			continue
		}
		r, size := utf8.DecodeRune(value)
		if r == utf8.RuneError && size == 1 {
			writeEscapedHex(&out, uint64(value[0]), 2, 'x')
			value = value[1:]
			continue
		}
		if safeRune(r) {
			out.WriteRune(r)
		} else if r <= 0xff {
			writeEscapedHex(&out, uint64(r), 2, 'x')
		} else if r <= 0xffff {
			writeEscapedHex(&out, uint64(r), 4, 'u')
		} else {
			writeEscapedHex(&out, uint64(r), 8, 'U')
		}
		value = value[size:]
	}
	return out.String()
}

func safeRune(r rune) bool {
	if !unicode.IsGraphic(r) || unicode.IsControl(r) {
		return false
	}
	// Bidirectional formatting/isolation controls can visually reorder the
	// reviewed target and are escaped even though terminals may render them.
	return !(r == '\u061c' || r == '\u200e' || r == '\u200f' ||
		(r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069'))
}

func writeEscapedHex(out *strings.Builder, value uint64, width int, marker byte) {
	out.WriteByte('\\')
	out.WriteByte(marker)
	digits := strconv.FormatUint(value, 16)
	for i := len(digits); i < width; i++ {
		out.WriteByte('0')
	}
	out.WriteString(digits)
}

func ensureJSONEOF(dec *json.Decoder) error {
	var extra any
	err := dec.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return errors.New("trailing JSON")
}

func denied(message string) error {
	return domain.Failure("POLICY_DENIED", message, 12)
}

type approvalTerminal interface {
	WriteString(string) error
	ReadLine(string) (string, error)
	ReadPassword(string) ([]byte, error)
	Close() error
}

func approvalInputError(ctx context.Context, message string) error {
	if err := domain.ContextError(ctx.Err()); err != nil {
		return err
	}
	return denied(message)
}
