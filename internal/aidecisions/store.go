package aidecisions

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	dotexec "github.com/STAIxBWLB/dotfiles/internal/exec"
	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

type Store struct{ Home string }

var now = time.Now // Only tests change it.

// recordedAt is RFC 3339 with all nine digits of the fraction, so that the size
// of a decision does not depend on the clock.
const recordedAt = "2006-01-02T15:04:05.000000000Z"

type record struct {
	Decision   Decision `json:"decision"`
	Historical *bool    `json:"historical"`
	RecordedAt string   `json:"recorded_at"`
	Checksum   string   `json:"checksum"`
}

type document struct {
	Records []record `json:"records"`
}

type chain struct {
	byID      map[string]record
	successor map[string]string
	current   map[string]string
}

func (doc document) index() (chain, error) {
	c := chain{map[string]record{}, map[string]string{}, map[string]string{}}
	for _, r := range doc.Records {
		d := r.Decision
		if _, exists := c.byID[d.ID]; exists {
			return c, errors.New("duplicate decision ID")
		}
		c.byID[d.ID] = r
		if prev := d.Supersedes; prev != "" {
			if other := c.successor[prev]; other != "" {
				return c, fmt.Errorf("a decision can have only one successor, but %s is named by both %s and %s", prev, other, d.ID)
			}
			c.successor[prev] = d.ID
		}
	}
	// Recheck every edge, including historical links whose target just arrived.
	done := map[string]bool{}
	for id, r := range c.byID {
		d := r.Decision
		if prev := d.Supersedes; prev != "" {
			p, ok := c.byID[prev]
			if !ok && !*r.Historical {
				return c, errors.New("supersedes names a missing decision")
			}
			if ok && (p.Decision.Scope != d.Scope || *r.Historical && !*p.Historical) {
				return c, errors.New("supersedes must stay in scope and historical decisions can replace only historical ones")
			}
		}
		if !*r.Historical && c.successor[id] == "" {
			if c.current[d.Scope] != "" {
				return c, errors.New("more than one current decision in a scope")
			}
			c.current[d.Scope] = id
		}
		path := map[string]bool{}
		for k := id; k != "" && !done[k]; k = c.successor[k] {
			if path[k] {
				return c, errors.New("supersedes would form a cycle")
			}
			path[k] = true
		}
		for k := range path {
			done[k] = true
		}
	}
	return c, nil
}

func load(dir string) (document, chain, error) {
	var doc document
	path := filepath.Join(dir, "decisions.json")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return doc, chain{}, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return doc, chain{}, errors.New("decisions.json must be a regular file with mode 0600. Restore its file or permissions")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return doc, chain{}, errors.New("cannot read decisions.json. Check permissions")
	}
	c, err := doc.decodeStored(data)
	if err != nil {
		return doc, chain{}, fmt.Errorf("invalid decisions.json: %w. Restore decisions.json from a backup and retry", err)
	}
	return doc, c, nil
}

// Validate the stored chain before adding input so only existing damage
// prompts a restore. A conflicting new link needs a correction to the input.
func (doc *document) decodeStored(data []byte) (chain, error) {
	if err := decode(data, doc); err != nil {
		return chain{}, err
	}
	return doc.check()
}

// check applies to a stored record and an imported one alike.
func (doc document) check() (chain, error) {
	if doc.Records == nil {
		return chain{}, errors.New("no records array")
	}
	for i, r := range doc.Records {
		if err := r.check(i + 1); err != nil {
			return chain{}, err
		}
	}
	return doc.index()
}

// check names the record by its number until its ID is known to be valid.
func (r record) check(number int) error {
	if err := r.Decision.validate(); err != nil {
		return fmt.Errorf("record %d: %w", number, err)
	}
	if err := r.checkFields(); err != nil {
		return fmt.Errorf("decision %s: %w", r.Decision.ID, err)
	}
	return nil
}

func (r record) checkFields() error {
	if r.Historical == nil {
		return errors.New("the historical flag is missing")
	}
	if !utc(r.RecordedAt) {
		return errors.New("recorded_at is not a UTC time")
	}
	if r.Checksum != r.Decision.digest() {
		return errors.New("the checksum does not match the content")
	}
	if !*r.Historical {
		for _, choice := range r.Decision.Choices {
			if err := choice.checkStored(); err != nil {
				return err
			}
		}
	}
	return nil
}

// lock keeps select and import from overwriting each other's records.
func lock(dir string) (func(), error) {
	release, err := fileutil.AcquirePIDLock(filepath.Join(dir, ".decisions.lock"), fileutil.LockOptions{Label: "another selection is running"})
	if err != nil {
		return nil, errors.New("cannot lock decisions.json. Check permissions or retry after the other selection or import finishes")
	}
	return release, nil
}

func readInput(file string) (Decision, error) {
	var d Decision
	f, err := os.Open(file)
	if err != nil {
		return d, errors.New("cannot open the decision file. Check the path and permissions")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		return d, errors.New("supply a readable decision file of at most 1 MiB")
	}
	if err := decode(data, &d); err != nil {
		return d, err
	}
	return d, d.validate()
}

// equalInput ignores only omitted fields filled at recording time. It needs
// neither today's catalog nor a still-available evaluation.
func equalInput(in, old Decision, historical bool) bool {
	if !historical && len(in.Choices) == len(old.Choices) {
		for i := range in.Choices {
			oldPicks := old.Choices[i].selections()
			picks := in.Choices[i].selections()
			if len(picks) != len(oldPicks) {
				return false
			}
			for j, v := range picks {
				prev := oldPicks[j]
				if v.ProfileChecksum == "" {
					v.ProfileChecksum = prev.ProfileChecksum
				}
				if v.Model == "" {
					v.Model = prev.Model
				}
				if v.Variant == nil {
					v.Variant = prev.Variant
				}
				if len(v.Evidence) != len(prev.Evidence) {
					return false
				}
				for k, e := range v.Evidence {
					if e.Checksum == "" {
						v.Evidence[k].Checksum = prev.Evidence[k].Checksum
					}
				}
			}
		}
	}
	a, _ := aieval.CanonicalJSON(in, false)
	b, _ := aieval.CanonicalJSON(old, false)
	return bytes.Equal(a, b)
}

func (s Store) Select(file string, historical, dryRun bool) (result SelectReport, err error) {
	result = SelectReport{Schema: "dot.ai.decision.select/v1", DryRun: dryRun, Historical: historical, Outcome: "refused", References: []Reference{}}
	defer func() {
		if err != nil {
			result.Reason = err.Error()
		}
	}()
	d, err := readInput(file)
	if err != nil {
		return result, err
	}
	result.ID, result.Scope = d.ID, d.Scope
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(!dryRun)
	if err != nil {
		return result, err
	}
	if !dryRun {
		release, err := lock(dir)
		if err != nil {
			return result, err
		}
		defer release()
	}
	doc, c, err := load(dir)
	if err != nil {
		return result, err
	}
	if old, ok := c.byID[d.ID]; ok {
		if *old.Historical != historical || !equalInput(d, old.Decision, historical) {
			return result, errors.New("decision ID already recorded with different content. Use a new ID with supersedes")
		}
		result.Outcome = "already recorded"
		result.Checksum = old.Checksum
		result.References = s.lookup().references(old.Decision, c, true)
		return result, nil
	}
	refs := s.lookup()
	if !historical {
		if current := c.current[d.Scope]; current != "" && d.Supersedes != current {
			return result, fmt.Errorf("set supersedes to the current decision %s", current)
		}
		for i := range d.Choices {
			if err := refs.fill(&d.Choices[i]); err != nil {
				result.References = refs.references(d, c, true)
				return result, err
			}
		}
	}
	r := record{d, &historical, now().UTC().Format(recordedAt), d.digest()}
	if limit := r.overLimit(); limit != "" {
		return result, fmt.Errorf("with its catalog values the decision is %s, so its export could not be imported. Select fewer profiles or shorten their variants in the catalog", limit)
	}
	doc.Records = append(doc.Records, r)
	if _, err := doc.index(); err != nil {
		return result, fmt.Errorf("%w. Correct supersedes using dot ai eval decisions list and retry", err)
	}
	if !dryRun {
		if err := doc.save(dir); err != nil {
			return result, err
		}
	}
	result.Outcome = "stored"
	result.Checksum = r.Checksum
	result.References = refs.references(d, c, true)
	return result, nil
}

func (l lookup) fill(c *Choice) error {
	if l.profiles == nil {
		return errors.New("cannot read the profile catalog. Check profiles list")
	}
	for _, r := range c.Rejected {
		if _, ok := l.profiles[r.Profile]; !ok {
			return errors.New("rejected profile is missing from the catalog. Choose an ID from dot ai models profiles list")
		}
	}
	need := map[exceptionKey]bool{}
	for _, v := range c.selections() {
		p, ok := l.profiles[v.Profile]
		if !ok || l.replaced[v.Profile] {
			return errors.New("choose a current profile from profiles list")
		}
		digest, err := aiprofiles.ProfileDigest(p)
		if err != nil {
			return err
		}
		if v.ProfileChecksum != "" && v.ProfileChecksum != digest || v.Model != "" && v.Model != p.Model || v.Variant != nil && !reflect.DeepEqual(v.Variant, p.Variant) {
			return errors.New("profile_checksum, model or variant differs from the catalog. Check dot ai models profiles show or omit those fields to use the catalog values")
		}
		v.ProfileChecksum, v.Model, v.Variant = digest, p.Model, p.Variant
		if len(v.Routes) == 0 {
			return errors.New("supply at least one route for each selected profile")
		}
		routes := map[Route]bool{}
		for _, r := range p.Routes {
			routes[Route{r.Gateway, r.Model}] = r.Restricted
		}
		for _, r := range v.Routes {
			restricted, ok := routes[r]
			if !ok {
				return errors.New("choose a route listed by the profile")
			}
			if restricted {
				need[exceptionKey{v.Profile, "restricted-route"}] = true
			}
		}
		if len(v.Evidence) == 0 {
			need[exceptionKey{v.Profile, "no-evidence"}] = true
		}
		for i, e := range v.Evidence {
			if !l.readable {
				return errors.New("cannot read accepted evaluations. Check eval show")
			}
			sum := l.runs[e.Run]
			if sum == "" || e.Checksum != "" && e.Checksum != sum {
				return errors.New("evidence run missing or checksum changed. Check eval show")
			}
			v.Evidence[i].Checksum = sum
		}
	}
	for _, e := range c.Exceptions {
		k := exceptionKey{e.Profile, e.Code}
		if !need[k] {
			return errors.New("remove the unnecessary exception")
		}
		delete(need, k)
	}
	for _, v := range c.selections() {
		for _, code := range []string{"restricted-route", "no-evidence"} {
			if need[exceptionKey{v.Profile, code}] {
				return fmt.Errorf("supply a %s exception for %s", code, v.Profile)
			}
		}
	}
	return nil
}

// The catalog may have changed. Check only invariants recoverable from the record.
func (c Choice) checkStored() error {
	gaps := map[string]bool{}
	for _, e := range c.Exceptions {
		if e.Code == "no-evidence" {
			gaps[e.Profile] = true
		}
	}
	for _, v := range c.selections() {
		if v.Model == "" || v.ProfileChecksum == "" || len(v.Routes) == 0 || gaps[v.Profile] != (len(v.Evidence) == 0) {
			return errors.New("incomplete selection or inconsistent no-evidence exception")
		}
		for _, e := range v.Evidence {
			if e.Checksum == "" {
				return errors.New("missing evidence checksum")
			}
		}
	}
	return nil
}

func (doc document) save(dir string) error {
	data, err := aieval.CanonicalJSON(doc, true)
	if err != nil {
		return err
	}
	if err := dotexec.NewRunner(false, slog.Default()).WriteFileAtomic(filepath.Join(dir, "decisions.json"), data, 0600); err != nil {
		return errors.New("cannot write decisions.json. Check permissions and free space")
	}
	return nil
}
