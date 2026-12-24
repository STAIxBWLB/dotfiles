package aiprofiles

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type SetOptions struct {
	NewID                           string
	Routes, Roles                   []string
	ClearRoutes, ClearRoles, DryRun bool
	Judgment, Reason                *string
}

type SetReport struct {
	Schema     string `json:"schema"`
	DryRun     bool   `json:"dry_run"`
	ID         string `json:"id"`
	Supersedes string `json:"supersedes"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
}

func (c Catalog) Set(id string, opts SetOptions) (SetReport, error) {
	result := SetReport{Schema: "dot.ai.profiles.set/v1", DryRun: opts.DryRun, Outcome: "refused"}
	if validID.MatchString(id) && !looksLikeCredential(id) {
		result.Supersedes = id
	}
	if validID.MatchString(opts.NewID) && !looksLikeCredential(opts.NewID) {
		result.ID = opts.NewID
	}
	var err error
	switch {
	case result.Supersedes == "":
		err = errors.New("invalid profile ID. Use an ID from profiles list")
	case opts.NewID == "":
		err = errors.New("supply the required --new-id")
	case result.ID == "":
		err = errors.New("invalid --new-id. Use 1-64 characters from a-z, 0-9, dot, underscore and hyphen, starting with a letter or digit")
	default:
		err = c.set(id, opts)
	}
	if err != nil {
		result.Reason = err.Error()
		return result, err
	}
	result.Outcome = "stored"
	return result, nil
}

func (c Catalog) set(id string, opts SetOptions) error {
	if err := c.checkHome(); err != nil {
		return err
	}
	// A missing catalog cannot supply a source. Avoid creating directories for it.
	if !opts.DryRun {
		if err := c.checkDir(c.dir); err != nil {
			if os.IsNotExist(err) {
				return errors.New("unknown profile ID. Use an ID from profiles list")
			}
			return err
		}
		release, err := c.lock()
		if err != nil {
			return err
		}
		defer release()
	}
	profiles, err := c.load()
	if err != nil {
		return err
	}
	var old Profile
	var replacement string
	var taken bool
	for _, p := range profiles {
		if p.ID == id {
			old = p
		}
		// A missing predecessor is already superseded if its ID is reused.
		if p.ID == opts.NewID || p.Supersedes == opts.NewID {
			taken = true
		}
		if p.Supersedes == id {
			replacement = p.ID
		}
	}
	if old.ID == "" {
		return errors.New("unknown profile ID. Use an ID from profiles list")
	}
	if replacement != "" {
		return fmt.Errorf("profile already superseded by %s. Use the current profile", replacement)
	}
	if taken {
		return errors.New("--new-id is already in use. Choose another profile ID")
	}
	now := time.Now().UTC()
	next := old
	next.Judgments = slices.Clone(old.Judgments)
	if err := opts.apply(&next, now); err != nil {
		return err
	}
	before, err := contentDigest(old)
	if err != nil {
		return err
	}
	after, err := contentDigest(next)
	if err != nil {
		return err
	}
	if before == after {
		return errors.New("no changes to routes, roles or judgments. Supply a change and retry")
	}
	next.ID, next.Supersedes = opts.NewID, id
	next.Provenance = &Provenance{SourceName: "dot ai models profiles set", ImportedAt: now.Format(time.RFC3339Nano)}
	merged := append(profiles, next)
	if err := validateMerged(merged); err != nil {
		return err
	}
	if opts.DryRun {
		return nil
	}
	return c.save(merged)
}

var errMissingEquals = errors.New("missing '='. Use key=value pairs separated by commas")

func setFields(raw string, keys ...string) (map[string]string, error) {
	fields := map[string]string{}
	for part := range strings.SplitSeq(raw, ",") {
		key, value, ok := strings.Cut(part, "=")
		switch {
		case !ok:
			return nil, errMissingEquals
		case !slices.Contains(keys, key):
			return nil, fmt.Errorf("unknown key. Use %s", strings.Join(keys, ", "))
		case value == "":
			return nil, fmt.Errorf("empty value for %s. Supply a value after '='", key)
		case fields[key] != "":
			return nil, fmt.Errorf("repeated key %s. Give each key once", key)
		}
		fields[key] = value
	}
	return fields, nil
}

func (o SetOptions) apply(p *Profile, now time.Time) error {
	if o.ClearRoutes && len(o.Routes) > 0 {
		return errors.New("use either --clear-routes or --route")
	}
	if o.ClearRoles && len(o.Roles) > 0 {
		return errors.New("use either --clear-roles or --role")
	}
	if (o.Judgment == nil) != (o.Reason == nil) {
		return errors.New("use --judgment and --reason together")
	}
	if o.ClearRoutes || len(o.Routes) > 0 {
		p.Routes = nil
	}
	for _, raw := range o.Routes {
		f, err := setFields(raw, "gateway", "model", "fallback", "restricted")
		if errors.Is(err, errMissingEquals) {
			return fmt.Errorf("invalid --route: %w. For model IDs containing commas use export and import", err)
		}
		if err != nil {
			return fmt.Errorf("invalid --route: %w", err)
		}
		if v := f["restricted"]; v != "" && v != "true" && v != "false" {
			return errors.New("set restricted to true or false")
		}
		p.Routes = append(p.Routes, Route{Gateway: f["gateway"], Model: f["model"], Fallback: f["fallback"], Restricted: f["restricted"] == "true"})
	}
	if o.ClearRoles {
		p.Roles = nil
	}
	if len(o.Roles) > 0 {
		p.Roles = slices.Clone(p.Roles)
	}
	seen := map[string]bool{}
	for _, raw := range o.Roles {
		f, err := setFields(raw, "task", "role", "order")
		if err != nil {
			return fmt.Errorf("invalid --role: %w", err)
		}
		r := Role{Task: f["task"], Role: f["role"]}
		if seen[r.Task] {
			return errors.New("use only one --role per task")
		}
		seen[r.Task] = true
		if value := f["order"]; value != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return errors.New("use a positive integer for order")
			}
			r.Order = &n
		}
		if i := slices.IndexFunc(p.Roles, func(existing Role) bool { return existing.Task == r.Task }); i >= 0 {
			p.Roles[i] = r
		} else {
			p.Roles = append(p.Roles, r)
		}
	}
	if o.Judgment != nil {
		f, err := setFields(*o.Judgment, "task", "fit")
		if err != nil {
			return fmt.Errorf("invalid --judgment: %w", err)
		}
		p.Judgments = append(p.Judgments, Judgment{Task: f["task"], Fit: f["fit"], Reason: *o.Reason, Date: now.Format(time.DateOnly)})
	}
	return nil
}
