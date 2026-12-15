package changeauth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/avitamin/go-jiractl/internal/domain"
	"golang.org/x/crypto/ssh"
)

type fakeLoader struct {
	files  map[string][]byte
	system []byte
}

func (f fakeLoader) ReadRootFile(path string) ([]byte, error) {
	value, ok := f.files[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), value...), nil
}

func (f fakeLoader) SystemCAPEM() ([]byte, error) {
	if len(f.system) == 0 {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), f.system...), nil
}

type fakeTerminal struct {
	answer     string
	passphrase []byte
	display    strings.Builder
	closed     bool
}

func (f *fakeTerminal) WriteString(value string) error {
	_, err := f.display.WriteString(value)
	return err
}
func (f *fakeTerminal) ReadLine(string) (string, error) { return f.answer, nil }
func (f *fakeTerminal) ReadPassword(string) ([]byte, error) {
	return append([]byte(nil), f.passphrase...), nil
}
func (f *fakeTerminal) Close() error { f.closed = true; return nil }

const reviewPolicyRule = `[[sites.projects.rules]]
operation = "issue.transition"
from_status_id = "2"
transition_id = "42"
to_status_id = "3"
risk = "medium"
require_merge_request_url = true
`

func TestLoadSiteAndExactRules(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	policy := completePolicy(t, public) + strings.Replace(reviewPolicyRule, `risk = "medium"`, `risk = "low"`, 1) + "issue_type_ids = [\"20\",\"10\"]\n"
	ca := testCAPEM(t)
	p, err := load(policyPath, fakeLoader{
		files:  map[string][]byte{policyPath: []byte(policy)},
		system: ca,
	})
	if err != nil {
		t.Fatalf("load policy: %v", err)
	}
	if p.PlanTTL != 15*time.Minute {
		t.Fatalf("default plan lifetime: %v", p.PlanTTL)
	}
	site, err := p.Site("https://jira.example.test/context")
	if err != nil {
		t.Fatalf("find site: %v", err)
	}
	if site.PATEnv != "JIRA_PAT" || string(site.CAPEM) != string(ca) {
		t.Fatalf("unexpected site: %#v", site)
	}
	// Returned trust bytes must not alias policy storage.
	site.CAPEM[0] = 'x'
	again, _ := p.Site(site.BaseURL)
	if string(again.CAPEM) != string(ca) {
		t.Fatal("Site CAPEM aliases mutable caller memory")
	}

	low, err := site.Rule("10001", "comment.add", "", "", "")
	if err != nil || !reflect.DeepEqual(low, Rule{Risk: "low"}) {
		t.Fatalf("unexpected low rule: %#v, %v", low, err)
	}
	medium, err := site.Rule("10001", "issue.transition", "1", "31", "2")
	if err != nil || !reflect.DeepEqual(medium, Rule{Risk: "medium", Handoff: true}) {
		t.Fatalf("unexpected transition rule: %#v, %v", medium, err)
	}
	review, err := site.Rule("10001", "issue.transition", "2", "42", "3")
	if err != nil || !reflect.DeepEqual(review, Rule{Risk: "low", RequireMergeRequestURL: true, IssueTypeIDs: []string{"10", "20"}}) {
		t.Fatalf("unexpected code review rule: %#v, %v", review, err)
	}
	for _, mismatch := range [][3]string{{"9", "31", "2"}, {"1", "99", "2"}, {"1", "31", "9"}} {
		_, err = site.Rule("10001", "issue.transition", mismatch[0], mismatch[1], mismatch[2])
		assertDenied(t, err)
	}
	_, err = p.Site("https://jira.example.test/other")
	assertDenied(t, err)
}

func TestCommentFirstHandoffPolicy(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	base := completePolicy(t, public)
	commentFirst := strings.Replace(base, "handoff = true", "handoff = true\nhandoff_mode = \"comment_first\"", 1)
	p, err := load(policyPath, fakeLoader{files: map[string][]byte{policyPath: []byte(commentFirst)}, system: testCAPEM(t)})
	if err != nil {
		t.Fatal(err)
	}
	site, _ := p.Site("https://jira.example.test/context")
	rule, err := site.Rule("10001", "issue.transition", "1", "31", "2")
	if err != nil || rule.HandoffMode != "comment_first" {
		t.Fatalf("rule = %#v, err = %v", rule, err)
	}

	inline := strings.Replace(base, "handoff = true", "handoff = true\nhandoff_mode = \"inline\"", 1)
	p, err = load(policyPath, fakeLoader{files: map[string][]byte{policyPath: []byte(inline)}, system: testCAPEM(t)})
	if err != nil {
		t.Fatal(err)
	}
	site, _ = p.Site("https://jira.example.test/context")
	rule, _ = site.Rule("10001", "issue.transition", "1", "31", "2")
	if rule.HandoffMode != "" {
		t.Fatalf("inline mode was not normalized: %#v", rule)
	}

	for name, raw := range map[string]string{
		"unknown mode":               strings.Replace(base, "handoff = true", "handoff = true\nhandoff_mode = \"later\"", 1),
		"low risk":                   strings.Replace(commentFirst, "risk = \"medium\"\nhandoff = true", "risk = \"low\"\nhandoff = true", 1),
		"not handoff":                strings.Replace(commentFirst, "handoff = true", "handoff = false", 1),
		"missing comment permission": strings.Replace(commentFirst, "[[sites.projects.rules]]\noperation = \"comment.add\"\nrisk = \"low\"\n", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(policyPath, fakeLoader{files: map[string][]byte{policyPath: []byte(raw)}, system: testCAPEM(t)})
			assertDenied(t, err)
		})
	}
}

func TestSiteURLTrailingSlashAndCanonicalDuplicate(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	raw := completePolicy(t, public)
	const base = "https://jira.example.test/context"
	withSlash := strings.Replace(raw, base+"\"", base+"/\"", 1)
	if raw == withSlash {
		t.Fatal("synthetic site URL missing")
	}
	files := fakeLoader{files: map[string][]byte{policyPath: []byte(withSlash)}, system: testCAPEM(t)}
	p, err := load(policyPath, files)
	if err != nil {
		t.Fatal(err)
	}
	for _, lookup := range []string{base, base + "/"} {
		site, err := p.Site(lookup)
		if err != nil || site.BaseURL != base {
			t.Fatalf("lookup %q: site=%q, err=%v", lookup, site.BaseURL, err)
		}
	}
	start := strings.Index(raw, "[[sites]]")
	if start < 0 {
		t.Fatal("missing sites table")
	}
	files.files[policyPath] = []byte(withSlash + "\n" + raw[start:])
	if _, err := load(policyPath, files); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate site variants: %v", err)
	}
}

func TestLoadCustomCAAndRejectsUnsafeOrAmbiguousPolicy(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	base := completePolicy(t, public)
	ca := testCAPEM(t)
	custom := strings.Replace(base, "pat_env = \"JIRA_PAT\"", "pat_env = \"JIRA_PAT\"\nca_bundle = \"/etc/jiractl/ca.pem\"", 1)
	custom = strings.Replace(custom, "version = 1", "version = 1\nplan_ttl_seconds = 120", 1)
	p, err := load(policyPath, fakeLoader{files: map[string][]byte{
		policyPath: customBytes(custom), "/etc/jiractl/ca.pem": ca,
	}})
	if err != nil {
		t.Fatalf("load custom CA: %v", err)
	}
	if p.PlanTTL != 2*time.Minute {
		t.Fatalf("configured plan lifetime: %v", p.PlanTTL)
	}
	site, _ := p.Site("https://jira.example.test/context")
	if string(site.CAPEM) != string(ca) {
		t.Fatalf("unexpected custom CA: %q", site.CAPEM)
	}

	tests := map[string]string{

		"MR rule outside transition": strings.Replace(base, `operation = "issue.update"`, "operation = \"issue.update\"\nrequire_merge_request_url = true", 1),
		"empty scope":                base + reviewPolicyRule + "issue_type_ids = []",
		"duplicate scope":            base + reviewPolicyRule + `issue_type_ids = ["10","10"]`,
		"start and review":           base + reviewPolicyRule + "take_work = true",
		"unknown field":              strings.Replace(base, "version = 1", "version = 1\nunknown = true", 1),
		"zero plan lifetime":         strings.Replace(base, "version = 1", "version = 1\nplan_ttl_seconds = 0", 1),
		"overflow lifetime":          strings.Replace(base, "version = 1", "version = 1\nplan_ttl_seconds = 9223372036854775807", 1),
		"relative CA":                strings.Replace(base, "pat_env = \"JIRA_PAT\"", "pat_env = \"JIRA_PAT\"\nca_bundle = \"ca.pem\"", 1),
		"duplicate site":             base + "[[sites]]" + strings.SplitN(base, "[[sites]]", 2)[1],
		"incomplete graph":           strings.Replace(base, "to_status_id = \"2\"", "to_status_id = \"\"", 1),
		"medium without key":         strings.ReplaceAll(strings.Replace(base, "private_key_path = \"/keys/approval\"\n", "", 1), "trusted_public_key = \""+authorizedPublicKey(t, public)+"\"\n", ""),
	}
	for name, raw := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := load(policyPath, fakeLoader{files: map[string][]byte{policyPath: []byte(raw)}, system: ca})
			assertDenied(t, err)
		})
	}
	_, err = load(policyPath, fakeLoader{files: map[string][]byte{
		policyPath: []byte(custom), "/etc/jiractl/ca.pem": []byte("not a certificate"),
	}})
	assertDenied(t, err)
}

func TestApproveLowRequiresExplicitYesAndBindsMessage(t *testing.T) {
	p := &Policy{}
	terminal := &fakeTerminal{answer: "yes"}
	p.openTerminal = func(context.Context) (approvalTerminal, error) { return terminal, nil }
	approval, err := p.Approve(context.Background(), "low", []byte("comment APP-1\u202e"), []byte("line\x1b[31m\nnext\r"))
	if err != nil {
		t.Fatalf("approve low: %v", err)
	}
	display := terminal.display.String()
	if !terminal.closed || strings.Contains(display, "\x1b") || strings.Contains(display, "\u202e") ||
		!strings.Contains(display, `\x1b`) || !strings.Contains(display, `\u202e`) ||
		!strings.Contains(display, "line\\x1b[31m\n| next\\x0d") {
		t.Fatalf("preview was not safely displayed: %q", terminal.display.String())
	}
	if err := p.Verify("low", []byte("comment APP-1\u202e"), approval); err != nil {
		t.Fatalf("verify low: %v", err)
	}
	assertDenied(t, p.Verify("low", []byte("comment APP-2"), approval))
	assertDenied(t, p.Verify("low", []byte("comment APP-1\u202e"), append(append([]byte(nil), approval...), []byte("{}")...)))

	terminal = &fakeTerminal{answer: "Yes"}
	p.openTerminal = func(context.Context) (approvalTerminal, error) { return terminal, nil }
	_, err = p.Approve(context.Background(), "low", []byte("comment APP-1"), nil)
	assertDenied(t, err)
}

func TestApproveMediumEncryptedEd25519AndPolicyKeySwapping(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	_, otherPrivate, _ := ed25519.GenerateKey(rand.Reader)
	passphrase := []byte("synthetic phrase")
	encrypted := encryptedPrivateKey(t, private, passphrase)

	p := mediumPolicy(public, encrypted, passphrase)
	approval, err := p.Approve(context.Background(), "medium", []byte("update APP-1"), []byte("full change"))
	if err != nil {
		t.Fatalf("approve medium: %v", err)
	}
	if err := p.Verify("medium", []byte("update APP-1"), approval); err != nil {
		t.Fatalf("verify medium: %v", err)
	}
	assertDenied(t, p.Verify("medium", []byte("update APP-2"), approval))

	// Current policy is authoritative: an approval from the old pinned key is denied.
	otherPublic := otherPrivate.Public().(ed25519.PublicKey)
	swappedPolicy := mediumPolicy(otherPublic, encryptedPrivateKey(t, otherPrivate, passphrase), passphrase)
	assertDenied(t, swappedPolicy.Verify("medium", []byte("update APP-1"), approval))

	// Swapping only the private file is caught before signing.
	p.readPrivateKey = func(string) ([]byte, error) {
		return encryptedPrivateKey(t, otherPrivate, passphrase), nil
	}
	_, err = p.Approve(context.Background(), "medium", []byte("update APP-1"), nil)
	assertDenied(t, err)
}

func TestApproveMediumRejectsWrongPhraseUnencryptedKeyAndBadSignature(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	passphrase := []byte("right phrase")

	wrongPhrase := mediumPolicy(public, encryptedPrivateKey(t, private, passphrase), []byte("wrong phrase"))
	_, err := wrongPhrase.Approve(context.Background(), "medium", []byte("update APP-1"), nil)
	assertDenied(t, err)

	block, err := ssh.MarshalPrivateKey(private, "synthetic")
	if err != nil {
		t.Fatalf("marshal unencrypted key: %v", err)
	}
	unencrypted := mediumPolicy(public, pem.EncodeToMemory(block), passphrase)
	_, err = unencrypted.Approve(context.Background(), "medium", []byte("update APP-1"), nil)
	assertDenied(t, err)

	valid := mediumPolicy(public, encryptedPrivateKey(t, private, passphrase), passphrase)
	approval, err := valid.Approve(context.Background(), "medium", []byte("update APP-1"), nil)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	var token approvalToken
	if err := json.Unmarshal(approval, &token); err != nil {
		t.Fatal(err)
	}
	signature, _ := base64.RawURLEncoding.DecodeString(token.Signature)
	signature[0] ^= 0xff
	token.Signature = base64.RawURLEncoding.EncodeToString(signature)
	tampered, _ := json.Marshal(token)
	assertDenied(t, valid.Verify("medium", []byte("update APP-1"), tampered))
}

func TestReadPrivateKeyRejectsPermissionsAndSymlink(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key")
	if err := os.WriteFile(keyPath, []byte("synthetic"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateKey(keyPath); err == nil {
		t.Fatal("expected broad private-key permissions to be rejected")
	}
	if err := os.Chmod(keyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateKey(keyPath); err != nil {
		t.Fatalf("read secure private key: %v", err)
	}
	symlink := filepath.Join(dir, "key-link")
	if err := os.Symlink(keyPath, symlink); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivateKey(symlink); err == nil {
		t.Fatal("expected private-key symlink to be rejected")
	}
}

func TestOSSecureLoaderRejectsNonRootControlledPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.toml")
	if err := os.WriteFile(path, []byte("version = 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (osSecureLoader{}).ReadRootFile(path); err == nil {
		t.Fatal("expected user-controlled policy path to be rejected")
	}
}

func mediumPolicy(public ed25519.PublicKey, key, phrase []byte) *Policy {
	p := &Policy{
		privateKeyPath:   "/keys/approval",
		trustedPublicKey: append(ed25519.PublicKey(nil), public...),
		trustedKeyDigest: sha256Sum(public),
	}
	p.openTerminal = func(context.Context) (approvalTerminal, error) {
		return &fakeTerminal{answer: "yes", passphrase: phrase}, nil
	}
	p.readPrivateKey = func(string) ([]byte, error) { return append([]byte(nil), key...), nil }
	return p
}

func sha256Sum(value []byte) [32]byte {
	// Kept local to make constructed test policies match Load's pinned-key state.
	return sha256.Sum256(value)
}

func encryptedPrivateKey(t *testing.T, private ed25519.PrivateKey, phrase []byte) []byte {
	t.Helper()
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "synthetic", phrase)
	if err != nil {
		t.Fatalf("marshal encrypted key: %v", err)
	}
	return pem.EncodeToMemory(block)
}

func completePolicy(t *testing.T, public ed25519.PublicKey) string {
	t.Helper()
	return `version = 1
[approval]
private_key_path = "/keys/approval"
trusted_public_key = "` + authorizedPublicKey(t, public) + `"
[[sites]]
base_url = "https://jira.example.test/context"
pat_env = "JIRA_PAT"
[[sites.projects]]
id = "10001"
[[sites.projects.rules]]
operation = "comment.add"
risk = "low"
[[sites.projects.rules]]
operation = "issue.update"
risk = "medium"
[[sites.projects.rules]]
operation = "issue.transition"
from_status_id = "1"
transition_id = "31"
to_status_id = "2"
risk = "medium"
handoff = true
`
}

func authorizedPublicKey(t *testing.T, public ed25519.PublicKey) string {
	t.Helper()
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
}

func customBytes(value string) []byte { return []byte(value) }

func testCAPEM(t *testing.T) []byte {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "synthetic CA"},
		NotBefore:             time.Unix(1, 0),
		NotAfter:              time.Unix(4102444800, 0),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func assertDenied(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected POLICY_DENIED")
	}
	var failure *domain.Error
	if !errors.As(err, &failure) || failure.Code != "POLICY_DENIED" || failure.Exit != 12 {
		t.Fatalf("expected POLICY_DENIED exit 12, got %T: %v", err, err)
	}
}

func TestComputedMediumWithLowRules(t *testing.T) {
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	phrase := []byte("synthetic owner")
	source := strings.ReplaceAll(completePolicy(t, public), `risk = "medium"`, `risk = "low"`)
	files := fakeLoader{files: map[string][]byte{policyPath: []byte(source)}, system: testCAPEM(t)}
	policy, err := load(policyPath, files)
	if err != nil {
		t.Fatal(err)
	}
	policy.openTerminal = func(context.Context) (approvalTerminal, error) {
		return &fakeTerminal{answer: "yes", passphrase: phrase}, nil
	}
	policy.readPrivateKey = func(string) ([]byte, error) { return encryptedPrivateKey(t, private, phrase), nil }
	token, err := policy.Approve(context.Background(), "medium", []byte("whole plan"), []byte("old and new"))
	if err != nil {
		t.Fatal(err)
	}
	if err = policy.Verify("medium", []byte("whole plan"), token); err != nil {
		t.Fatal(err)
	}
	files.files[policyPath] = []byte("version = 1\n" + source[strings.Index(source, "[[sites]]"):])
	policy, err = load(policyPath, files)
	if err != nil {
		t.Fatal(err)
	}
	policy.openTerminal = func(context.Context) (approvalTerminal, error) {
		t.Fatal("missing key must be diagnosed before opening terminal")
		return nil, nil
	}
	_, err = policy.Approve(context.Background(), "medium", nil, nil)
	assertDenied(t, err)
	assertDenied(t, policy.Verify("medium", []byte("whole plan"), token))
}
