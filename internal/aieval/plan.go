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
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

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
	// Images holds the image of each repository case, in the order of the
	// cases. Other trials have none, so their checksum does not change.
	Images []ResolvedImage `json:"images,omitempty"`

	// Repositories is what plan and the preview show of the repository cases.
	// The plan file does not hold it.
	Repositories []PlanRepository `json:"-"`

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
	return NewPlanContext(context.Background(), resolved, harnessVersion)
}

// NewPlanContext is NewPlan with a context. A trial with repository cases reads
// their commits and images, which can take time. It starts no container.
func NewPlanContext(ctx context.Context, resolved ResolvedTrial, harnessVersion string) (Plan, error) {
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
		runner, err := connectRuntime(ctx, resolved.Endpoint.KeyEnv)
		if err != nil {
			return Plan{}, err
		}
		repos, images, err := inspectRepositories(ctx, runner, resolved.Trial)
		if err != nil {
			return Plan{}, err
		}
		plan.Images = images
		plan.Repositories = planRepositories(plan, repos)
	}
	checksum, err := plan.checksum()
	if err != nil {
		return Plan{}, err
	}
	plan.Checksum = checksum
	return plan, nil
}

// ResolvedImage is the local image of a repository case. run refuses a plan
// whose image name leads to another ID.
type ResolvedImage struct {
	Case     string `json:"case"`
	ID       string `json:"id"`
	Platform string `json:"platform"`
}

// PlanRepository is what an operator reviews of a repository case.
type PlanRepository struct {
	ID           string            `json:"id"`
	Source       string            `json:"source"`
	Base         string            `json:"base"`
	Reference    string            `json:"reference"`
	ImageID      string            `json:"image_id"`
	Platform     string            `json:"platform"`
	BuildCommand []string          `json:"build_command,omitempty"`
	Command      []string          `json:"command"`
	SentFiles    []PlanContextFile `json:"files_sent_to_endpoint"`
}

// PlanContextFile is a file that goes to the endpoint with the prompt.
type PlanContextFile struct {
	Path string `json:"path"`
	Size int64  `json:"size_bytes"`
}

func planRepositories(plan Plan, repos []repository) []PlanRepository {
	var out []PlanRepository
	for _, tc := range plan.Trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		rc, image := tc.Repository, plan.Images[len(out)]
		entry := PlanRepository{
			ID: tc.ID, Source: rc.Source, Base: rc.Base, Reference: rc.Reference, ImageID: image.ID, Platform: image.Platform,
			BuildCommand: rc.BuildCommand, Command: rc.Command, SentFiles: []PlanContextFile{},
		}
		for _, f := range repos[len(out)].context {
			entry.SentFiles = append(entry.SentFiles, PlanContextFile{Path: f.path, Size: f.size})
		}
		out = append(out, entry)
	}
	return out
}

// PrintRepositories writes the repository cases of a plan as text. show makes a
// value safe for a terminal.
func PrintRepositories(w io.Writer, plan Plan, show func(string) string) error {
	var b strings.Builder
	words := func(name string, list []string) {
		if len(list) > 0 {
			// As a JSON list, so the borders of the arguments show.
			text, _ := json.Marshal(list) // Strings always encode.
			fmt.Fprintf(&b, "    %s %s\n", name, show(string(text)))
		}
	}
	for _, r := range plan.Repositories {
		fmt.Fprintf(&b, "  case %s: repository %s, base %s, reference %s\n", r.ID, show(r.Source), r.Base, r.Reference)
		fmt.Fprintf(&b, "    image %s (%s)\n", r.ImageID, show(r.Platform))
		words("build command", r.BuildCommand)
		words("command", r.Command)
		if len(r.SentFiles) == 0 {
			b.WriteString("    no file is sent to the endpoint, only the prompt and the names of edit_paths\n")
			continue
		}
		b.WriteString("    these files are sent to the endpoint with the prompt:\n")
		for _, f := range r.SentFiles {
			fmt.Fprintf(&b, "      %s (%d bytes)\n", show(f.Path), f.Size)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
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
	// One image per repository case, in the same order.
	mismatch := errors.New("plan field images does not match its repository cases. Run dot ai eval plan again")
	var images int
	for _, tc := range p.Trial.Cases {
		if tc.Kind != "repository" {
			continue
		}
		if images == len(p.Images) || p.Images[images].Case != tc.ID || !validImageID.MatchString(p.Images[images].ID) || p.Images[images].Platform == "" {
			return mismatch
		}
		images++
	}
	if images != len(p.Images) {
		return mismatch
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
	if err := s.CheckOutput(path, "plan output"); err != nil {
		return err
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
	private := setPrivate(file)
	var err error
	if private {
		_, err = file.Write(data)
	}
	if err = errors.Join(err, file.Close()); private && err == nil {
		return nil
	}
	if os.Remove(file.Name()) != nil {
		return fmt.Errorf("cannot write the plan file, and the incomplete file %s could not be removed. Check the output directory, remove the file and retry", file.Name())
	}
	if !private {
		return errors.New("cannot set mode 0600 on the plan file. Choose an --output path on a file system that supports file modes")
	}
	return errors.New("cannot write the plan file. Check the output directory and retry")
}

// CheckOutput refuses a new file at path that would lie in the AI state
// directory or take the place of a directory that leads to it. That directory
// also holds the profiles, the decisions, the promotion journal and the
// adoption receipts, and a file there can be read as one of them.
//
// It compares directories by identity, so links above the state directory,
// mounts, ".." and another letter case do not hide it. That needs a complete
// view: the home and the parent of path have to exist, and each step from the
// home to the stores is a directory or is absent. Everything else is refused.
//
// Inside the state directory a link to a directory is refused, whatever path
// is: dot makes none there, and following it could lead through more links.
//
// The errors name paths from the home only, because JSON reports hold them.
func (s Store) CheckOutput(path, artifact string) error {
	unchecked := "cannot check that the " + artifact + " path is outside the AI state directory, because "
	if s.dir == "" {
		return errors.New(unchecked + "the home is not an absolute path. Pass an absolute path with --home or DOTFILES_HOME")
	}
	home, err := realDir(s.home)
	if err != nil {
		return errors.New(unchecked + "the home is missing, is not a directory or cannot be read. Create the home, or select an existing one with --home or DOTFILES_HOME")
	}
	refused := errors.New("the " + artifact + " path is inside the AI state directory of this home (" + stateDir + ") or takes the place of a directory that leads to it. Choose an --output path outside it")
	parent, name := filepath.Split(path)
	if !filepath.IsAbs(parent) {
		// The working directory can be named by a link, whose own parents are not
		// those of the directory. Join would drop a ".." together with a link.
		dir, err := os.Getwd()
		if err != nil {
			return errors.New("cannot read the working directory. Name an absolute --output path")
		}
		parent = dir + string(filepath.Separator) + parent
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return errors.New("cannot write the " + artifact + ": its parent directory is missing or cannot be read. Create the directory or choose another --output path outside the AI state directory")
	}
	// The real path of each step that exists, by its path from the home.
	steps := map[string]string{".": home}
	evalDir := filepath.Join(stateDir, "eval")
	for _, step := range []string{
		".local", ".local/share", ".local/share/dotfiles", stateDir, evalDir,
		filepath.Join(evalDir, acceptedSet), filepath.Join(evalDir, quarantineSet), filepath.Join(evalDir, journalDir),
	} {
		above, ok := steps[filepath.Dir(step)]
		if !ok {
			continue
		}
		if foldName(name) == foldName(filepath.Base(step)) && SameDir(parent, above) {
			return refused
		}
		dir := filepath.Join(above, filepath.Base(step))
		real, err := realDir(dir)
		_, inState := steps[stateDir]
		switch {
		case err != nil && absent(dir):
		case err != nil || inState && isLink(dir):
			return errors.New(unchecked + obstacle(step, dir, err))
		default:
			steps[step] = real
		}
	}
	var above []os.FileInfo
	for ; ; parent = filepath.Dir(parent) {
		info, err := os.Stat(parent)
		if err != nil {
			return errors.New("cannot read a directory above the " + artifact + " path. Choose another --output path outside the AI state directory")
		}
		above = append(above, info)
		if parent == filepath.Dir(parent) {
			break
		}
	}
	real, ok := steps[stateDir]
	if !ok {
		return nil
	}
	held, problem := searchState(real, above)
	if held {
		return refused
	}
	if problem != "" {
		return errors.New(unchecked + problem)
	}
	return nil
}

// searchState reports whether one of the directories above an output path is
// the state directory at root or lies in it, and else the first obstacle to a
// complete view. Each directory of the state counts: a mount can give one of
// them another path, whose parents are not those of the state.
func searchState(root string, above []os.FileInfo) (held bool, problem string) {
	_ = filepath.WalkDir(root, func(dir string, entry os.DirEntry, err error) error {
		link := entry != nil && entry.Type()&os.ModeSymlink != 0
		if err == nil && !link && !entry.IsDir() {
			return nil
		}
		var info os.FileInfo
		if err == nil {
			info, err = os.Stat(dir)
		}
		switch {
		case err != nil && absent(dir), err == nil && link && !info.IsDir():
		case err != nil || link:
			if problem == "" {
				problem = obstacle(stateDir+strings.TrimPrefix(dir, root), dir, err)
			}
		case slices.ContainsFunc(above, func(a os.FileInfo) bool { return os.SameFile(a, info) }):
			held = true
			return filepath.SkipAll
		}
		return nil
	})
	return held, problem
}

// realDir resolves the links of path, which has to lead to a directory.
func realDir(path string) (string, error) {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(real)
	if err == nil && !info.IsDir() {
		err = syscall.ENOTDIR
	}
	return real, err
}

// absent reports that nothing has the name path, not even a broken link.
func absent(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

func isLink(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

// obstacle says why path is no directory that can be read, or with no err why
// a link to one is refused, and what to do. name is path as seen from the home.
func obstacle(name, path string, err error) string {
	info, statErr := os.Lstat(path)
	switch {
	case err == nil:
		return fmt.Sprintf("%q in the home is a symbolic link to a directory. Links to directories are not allowed inside the AI state directory. Replace the link with the directory itself, or remove it, and retry", name)
	case statErr != nil || errors.Is(err, os.ErrPermission):
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Sprintf("%q in the home is a symbolic link that does not lead to an existing directory. Repair or remove the link and retry", name)
	case !info.IsDir():
		return fmt.Sprintf("%q in the home is not a directory. Move it aside, or select the correct home with --home, and retry", name)
	}
	return fmt.Sprintf("%q in the home cannot be read. Make it and the directories above it readable for you and retry", name)
}

// foldName gives names that a file system may take for one name the same text.
func foldName(name string) string {
	return norm.NFC.String(cases.Fold().String(norm.NFD.String(name)))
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
// variable but never its value.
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
	// Repositories is absent from a plan without repository cases.
	Repositories []PlanRepository `json:"repositories,omitempty"`
}

func (p Plan) Summary(keySet bool) PlanSummary {
	return PlanSummary{
		Schema:       "dot.ai.eval.plan.summary/v1",
		ID:           p.Trial.ID,
		Route:        p.Route,
		Gateway:      p.Gateway,
		URL:          p.URL,
		Model:        p.Trial.Model,
		Harness:      p.Harness,
		Requests:     p.Requests,
		TokenBudget:  p.TokenBudget,
		Checksum:     p.Checksum,
		KeyEnv:       p.KeyEnv,
		KeySet:       keySet,
		Repositories: p.Repositories,
	}
}
