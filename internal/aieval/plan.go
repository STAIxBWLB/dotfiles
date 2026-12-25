package aieval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// PlanSchema is the exchange format for a reviewed plan. A plan binds a
// trial to a resolved URL, the harness version, and a checksum, so a
// run can refuse a plan that no longer describes what was reviewed.
const PlanSchema = "dot.ai.eval.plan/v1"

// Plan is what dot plan writes. It never carries a key value, only the
// name of the environment variable that holds one.
type Plan struct {
	Schema      string `json:"schema"`
	Harness     string `json:"harness_version"`
	Checksum    string `json:"checksum"`
	RandomToken string `json:"random_prefix_token"`
	URL         string `json:"url"`
	Route       string `json:"route"`
	Gateway     string `json:"gateway,omitempty"`
	Requests    int    `json:"requests"`
	TokenBudget int64  `json:"token_budget"`
	KeyEnv      string `json:"key_env,omitempty"`
	AllowHTTP   bool   `json:"allow_http,omitempty"`
	Trial       Trial  `json:"trial"`
	// Images holds the resolved image ID and platform of each
	// repository case, keyed by case ID. A trial without repository
	// cases leaves it empty, so its checksum is unchanged.
	Images map[string]ResolvedImage `json:"images,omitempty"`

	// Repositories holds the plan-time repository check results for
	// the plan output. It is not serialized: the plan file binds the
	// trial and the images, and the checks re-run at run time.
	Repositories []PlanRepositoryInfo `json:"-"`

	// ProvenanceName records the plan file's base name for the stored
	// run's provenance; it is set at load time, never serialized.
	ProvenanceName string `json:"-"`
	// SourceDigest is the SHA-256 of the plan file bytes as read; it is
	// set at load time, never serialized.
	SourceDigest string `json:"-"`
}

// NewPlan builds a plan from a resolved trial. The random prefix token
// keeps every request's first line unique, so a cold trial cannot share
// a prompt prefix with another request.
func NewPlan(resolved ResolvedTrial, harnessVersion string) (Plan, error) {
	return NewPlanWithRuntime(context.Background(), resolved, harnessVersion, nil)
}

// NewPlanWithRuntime is NewPlan with an explicit container runtime.
// Repository cases are checked against the Git objects and each image
// is resolved to its ID and platform before the plan is written; a
// trial without repository cases keeps the plain NewPlan behavior and
// its checksum.
func NewPlanWithRuntime(ctx context.Context, resolved ResolvedTrial, harnessVersion string, runner containerRunner) (Plan, error) {
	if harnessVersion == "" {
		return Plan{}, errors.New("harness version is missing. Run dot from a built binary")
	}
	var tokenBytes [16]byte
	if _, err := rand.Read(tokenBytes[:]); err != nil {
		return Plan{}, errors.New("cannot draw a random prefix token for the plan")
	}
	plan := Plan{
		Schema:      PlanSchema,
		Harness:     harnessVersion,
		RandomToken: hex.EncodeToString(tokenBytes[:]),
		URL:         resolved.URL,
		Route:       resolved.Route,
		Gateway:     resolved.Target,
		Requests:    resolved.Requests(),
		TokenBudget: resolved.TokenBudget(),
		KeyEnv:      resolved.Endpoint.KeyEnv,
		AllowHTTP:   resolved.Endpoint.AllowHTTP,
		Trial:       resolved.Trial,
	}
	if hasRepositoryCases(resolved.Trial) {
		if runner == nil {
			runner = newRuntimeRunner(resolved.Sandbox.Runtime)
		}
		if err := runner.checkLocal(ctx); err != nil {
			return Plan{}, err
		}
		infos, err := planRepositoryChecks(ctx, resolved.Trial)
		if err != nil {
			return Plan{}, err
		}
		plan.Repositories = infos
		for _, info := range infos {
			resolvedImage, err := runner.inspectImage(ctx, info.Image)
			if err != nil {
				return Plan{}, err
			}
			if plan.Images == nil {
				plan.Images = map[string]ResolvedImage{}
			}
			plan.Images[info.ID] = resolvedImage
		}
	}
	checksum, err := plan.checksum()
	if err != nil {
		return Plan{}, err
	}
	plan.Checksum = checksum
	return plan, nil
}

// ResolvedImage is the image ID and platform the plan resolved for a
// repository case. run refuses a plan whose image name now leads to
// another ID.
type ResolvedImage struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
}

// PlanRepositoryInfo is what the plan output shows per repository
// case: label, commits, image, commands and each context file with
// its size.
type PlanRepositoryInfo struct {
	ID           string
	Source       string
	Base         string
	Reference    string
	Image        string
	Command      []string
	BuildCommand []string
	Context      []PlanContextFile
}

type PlanContextFile struct {
	Path string
	Size int64
}

// PrintRepositoryPlan writes the per-case repository lines of the
// plan output: label, both commits, the image ID, the commands, and
// each context file with its size, and says these files are sent to
// the endpoint.
func PrintRepositoryPlan(w io.Writer, plan Plan) error {
	for _, info := range plan.Repositories {
		if _, err := fmt.Fprintf(w, "  repository %s %s base %s reference %s image %s\n",
			info.ID, info.Source, info.Base, info.Reference, plan.Images[info.ID].ID); err != nil {
			return err
		}
		if len(info.BuildCommand) > 0 {
			if _, err := fmt.Fprintf(w, "    build %s\n", strings.Join(info.BuildCommand, " ")); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "    command %s\n", strings.Join(info.Command, " ")); err != nil {
			return err
		}
		for _, file := range info.Context {
			if _, err := fmt.Fprintf(w, "    context %s %d bytes\n", file.Path, file.Size); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w, "    context files are sent to the endpoint with the prompt"); err != nil {
			return err
		}
	}
	return nil
}

func hasRepositoryCases(t Trial) bool {
	for _, c := range t.Cases {
		if c.Kind == "repository" {
			return true
		}
	}
	return false
}

// checksum covers every field except the checksum itself, so editing a
// plan after review changes the digest run checks.
func (p Plan) checksum() (string, error) {
	p.Checksum = ""
	data, err := CanonicalJSON(p, false)
	if err != nil {
		return "", err
	}
	return FileDigest(data), nil
}

// Verify reports whether the plan's checksum still matches its content.
func (p Plan) Verify() error {
	if p.Schema != PlanSchema {
		return errors.New("unsupported plan schema. Run dot ai eval plan again")
	}
	want, err := p.checksum()
	if err != nil || want != p.Checksum {
		return errors.New("plan checksum mismatch. The plan changed after review; run dot ai eval plan again")
	}
	return nil
}

// DecodePlan parses a plan file strictly, as with trials.
func DecodePlan(data []byte) (Plan, error) {
	var plan Plan
	if !utf8.Valid(data) {
		return plan, errors.New("plan file is not UTF-8. Run dot ai eval plan again")
	}
	if !json.Valid(data) {
		return plan, errors.New("malformed plan JSON. Run dot ai eval plan again")
	}
	if !ValidJSONSurrogates(data) {
		return plan, errors.New("plan JSON contains an unpaired UTF-16 surrogate escape. Run dot ai eval plan again")
	}
	if err := CheckJSON(data, reflect.TypeFor[Plan](), "plan", PlanSchema); err != nil {
		return plan, err
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		return plan, errors.New("invalid plan JSON value. Run dot ai eval plan again")
	}
	if err := plan.Verify(); err != nil {
		return plan, err
	}
	if err := plan.Trial.validate(); err != nil {
		return plan, err
	}
	// The checksum is made from the decoded plan, so it does not cover this.
	var given struct {
		Trial json.RawMessage `json:"trial"`
	}
	if err := json.Unmarshal(data, &given); err != nil {
		return plan, errors.New("invalid plan JSON value. Run dot ai eval plan again")
	}
	if err := plan.Trial.checkGiven(given.Trial); err != nil {
		return plan, err
	}
	return plan, plan.checkTrial()
}

// checkTrial refuses a plan whose outer fields do not follow from its trial.
// The checksum only shows that the file is whole: anyone can compute it again
// for a file that sends the key to another address than the trial names.
func (p Plan) checkTrial() error {
	want := ResolvedTrial{Trial: p.Trial, Route: "direct", URL: p.Trial.Endpoint.URL}
	if p.Trial.Endpoint.Gateway != "" {
		// Only a new resolution can check the URL, which run does.
		want.Route, want.Target, want.URL = "gateway", p.Trial.Endpoint.Gateway, p.URL
	}
	for _, field := range []struct {
		name string
		same bool
	}{
		{"route", p.Route == want.Route},
		{"gateway", p.Gateway == want.Target},
		{"url", p.URL == want.URL && config.ValidateGatewayEndpointURL(p.URL) == nil},
		{"key_env", p.KeyEnv == p.Trial.Endpoint.KeyEnv},
		{"allow_http", p.AllowHTTP == p.Trial.Endpoint.AllowHTTP},
		{"requests", p.Requests == want.Requests()},
		{"token_budget", p.TokenBudget == want.TokenBudget()},
		{"random_prefix_token", validToken.MatchString(p.RandomToken)},
	} {
		if !field.same {
			return fmt.Errorf("plan field %s does not match its trial. Run dot ai eval plan again", field.name)
		}
	}
	// Images must hold exactly one resolved image per repository
	// case, and no others.
	repoIDs := map[string]bool{}
	for _, tc := range p.Trial.Cases {
		if tc.Kind == "repository" {
			repoIDs[tc.ID] = true
		}
	}
	if len(p.Images) != len(repoIDs) {
		return errors.New("plan images do not match its repository cases. Run dot ai eval plan again")
	}
	for id := range p.Images {
		if !repoIDs[id] {
			return errors.New("plan images do not match its repository cases. Run dot ai eval plan again")
		}
	}
	return nil
}

var validToken = regexp.MustCompile(`^[0-9a-f]{32}$`)

// WritePlan writes the plan exclusively with owner-only permissions. An
// existing file is refused: a plan is reviewed before it runs, and a
// second plan for the same run must be written to a new path.
func (s Store) WritePlan(path string, plan Plan) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("plan output path is missing. Pass --output with a file path")
	}
	if s.contains(path) {
		return fmt.Errorf("plan output %s is inside the evaluation store %s or takes the place of its directory. Pass --output with another path", path, s.dir)
	}
	data, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return errors.New("cannot encode the plan. Retry the plan command")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("cannot write plan %s exclusively. Choose a new --output path", path)
	}
	return finishPlan(file, append(data, '\n'))
}

// finishPlan writes the file that this call has created. A part of a plan must
// not stay: it would also stand in the way of the next try.
func finishPlan(file *os.File, data []byte) error {
	_, err := file.Write(data)
	if err = errors.Join(err, file.Close()); err == nil {
		return nil
	}
	if os.Remove(file.Name()) != nil {
		return fmt.Errorf("cannot write the plan file, and the incomplete file %s could not be removed. Check the output directory, remove the file and retry", file.Name())
	}
	return errors.New("cannot write the plan file. Check the output directory and retry")
}

// contains reports whether a new file at path would lie in the store or take
// the place of a directory that leads to it. It compares directories by
// identity, so links, ".." and another letter case do not hide the store.
func (s Store) contains(path string) bool {
	parent, name := filepath.Split(path)
	if !filepath.IsAbs(parent) {
		// The working directory can be named by a link, whose own parents are not
		// those of the directory. Join would drop a ".." together with a link.
		dir, err := os.Getwd()
		if err != nil {
			return true
		}
		parent = dir + string(filepath.Separator) + parent
	}
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return false // Then the file cannot be created either.
	}
	// The home itself counts: it may not exist yet.
	for dir := s.dir; dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if strings.EqualFold(name, filepath.Base(dir)) && sameDir(parent, filepath.Dir(dir)) {
			return true
		}
		if dir == s.home {
			break
		}
	}
	for ; ; parent = filepath.Dir(parent) {
		if sameDir(parent, s.dir) {
			return true
		}
		if parent == filepath.Dir(parent) {
			return false
		}
	}
}

func sameDir(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}

// ReadPlan loads a plan file.
func ReadPlan(path string) (Plan, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Plan{}, errors.New("cannot read the plan file. Check its path and permissions")
	}
	plan, err := DecodePlan(data)
	if err != nil {
		return plan, err
	}
	plan.ProvenanceName = filepath.Base(path)
	plan.SourceDigest = FileDigest(data)
	return plan, nil
}

// PlanSummary is the human and JSON view of a plan. It names the key
// variable but never its value. Repository cases add their label,
// commits, resolved image, commands and context file sizes, and
// say the context files are sent to the endpoint.
type PlanSummary struct {
	Schema      string `json:"schema"`
	ID          string `json:"id"`
	Route       string `json:"route"`
	Gateway     string `json:"gateway,omitempty"`
	URL         string `json:"url"`
	Model       string `json:"model"`
	Harness     string `json:"harness_version"`
	Requests    int    `json:"requests"`
	TokenBudget int64  `json:"token_budget"`
	Checksum    string `json:"checksum"`
	KeyEnv      string `json:"key_env,omitempty"`
	KeySet      bool   `json:"key_set"`
	Repositories []PlanSummaryRepository `json:"repositories,omitempty"`
}

type PlanSummaryRepository struct {
	ID           string `json:"id"`
	Source       string `json:"source"`
	Base         string `json:"base"`
	Reference    string `json:"reference"`
	Image        string `json:"image"`
	ImageID      string `json:"image_id"`
	Platform     string `json:"platform,omitempty"`
	Command      []string `json:"command"`
	BuildCommand []string `json:"build_command,omitempty"`
	Context      []PlanContextFile `json:"context,omitempty"`
	ContextSent  bool   `json:"context_sent_to_endpoint"`
}

func (p Plan) Summary(keySet bool) PlanSummary {
	summary := PlanSummary{
		Schema:      "dot.ai.eval.plan.summary/v1",
		ID:          p.Trial.ID,
		Route:       p.Route,
		Gateway:     p.Gateway,
		URL:         p.URL,
		Model:       p.Trial.Model,
		Harness:     p.Harness,
		Requests:    p.Requests,
		TokenBudget: p.TokenBudget,
		Checksum:    p.Checksum,
		KeyEnv:      p.KeyEnv,
		KeySet:      keySet,
	}
	infos := p.Repositories
	if len(infos) == 0 {
		// A plan read from disk has no plan-time infos; rebuild
		// the repository details from the trial and Images.
		for _, tc := range p.Trial.Cases {
			if tc.Kind != "repository" {
				continue
			}
			rc := tc.Repository
			infos = append(infos, PlanRepositoryInfo{
				ID: tc.ID, Source: rc.Source, Base: rc.Base, Reference: rc.Reference,
				Image: rc.Image, Command: rc.Command, BuildCommand: rc.BuildCommand,
			})
		}
	}
	for _, info := range infos {
		entry := PlanSummaryRepository{
			ID: info.ID, Source: info.Source, Base: info.Base, Reference: info.Reference,
			Image: info.Image, Command: info.Command, BuildCommand: info.BuildCommand,
			Context: info.Context, ContextSent: true,
		}
		if resolved, ok := p.Images[info.ID]; ok {
			entry.ImageID = resolved.ID
			entry.Platform = resolved.Platform
		}
		summary.Repositories = append(summary.Repositories, entry)
	}
	return summary
}
