// Package aidecisions records offline selections without changing deployed state.
package aidecisions

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
	"unicode/utf8"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

const schema = "dot.ai.decision/v1"

type Decision struct {
	Schema     string   `json:"schema"`
	ID         string   `json:"id"`
	DecidedAt  string   `json:"decided_at"`
	Scope      string   `json:"scope"`
	Supersedes string   `json:"supersedes,omitempty"`
	Reason     string   `json:"reason"`
	Choices    []Choice `json:"choices"`
}

type Choice struct {
	Task       string      `json:"task"`
	Primary    Selection   `json:"primary"`
	Fallbacks  []Selection `json:"fallbacks,omitempty"`
	Rejected   []Rejection `json:"rejected,omitempty"`
	Exceptions []Exception `json:"exceptions,omitempty"`
}

type Selection struct {
	Profile         string              `json:"profile"`
	ProfileChecksum string              `json:"profile_checksum,omitempty"`
	Model           string              `json:"model,omitempty"`
	Variant         *aiprofiles.Variant `json:"variant,omitempty"`
	Routes          []Route             `json:"routes,omitempty"`
	Evidence        []Evidence          `json:"evidence,omitempty"`
}

type Route struct {
	Gateway string `json:"gateway"`
	Model   string `json:"model"`
}

type Evidence struct {
	Run      string `json:"run"`
	Checksum string `json:"checksum,omitempty"`
}

type Rejection struct {
	Profile string `json:"profile"`
	Reason  string `json:"reason"`
}

type Exception struct {
	Profile string `json:"profile"`
	Code    string `json:"code"`
	Reason  string `json:"reason"`
}

func decode[T any](data []byte, dst *T) error { return decodeAs(data, dst, schema) }

func decodeAs[T any](data []byte, dst *T, schemaName string) error {
	if !utf8.Valid(data) || !json.Valid(data) || !aieval.ValidJSONSurrogates(data) {
		return errors.New("invalid decision JSON. Use UTF-8 and check the file syntax")
	}
	if err := aieval.CheckJSON(data, reflect.TypeFor[T](), "decision", schemaName); err != nil {
		return err
	}
	if json.Unmarshal(data, dst) != nil {
		return errors.New("invalid decision value. Check field types")
	}
	return nil
}

func utc(s string) bool {
	t, err := time.Parse(time.RFC3339, s)
	_, offset := t.Zone()
	return err == nil && offset == 0
}

func (d Decision) digest() string {
	data, _ := aieval.CanonicalJSON(d, false) // Only strings, integers, slices and structs.
	return aieval.FileDigest(data)
}

func (d Decision) validate() error {
	if d.Schema != schema {
		return errors.New("use schema dot.ai.decision/v1")
	}
	if err := aiprofiles.CheckText("id", d.ID); err != nil {
		return err
	}
	if err := aiprofiles.CheckText("scope", d.Scope); err != nil {
		return err
	}
	if err := aiprofiles.CheckText("supersedes", d.Supersedes); err != nil {
		return err
	}
	if !aiprofiles.ValidID(d.ID) || !aiprofiles.ValidID(d.Scope) || d.Supersedes != "" && !aiprofiles.ValidID(d.Supersedes) {
		return errors.New("invalid id, scope or supersedes. Use profile IDs")
	}
	if !utc(d.DecidedAt) {
		return errors.New("decided_at must be an RFC 3339 time in UTC")
	}
	if d.Reason == "" || len(d.Choices) == 0 {
		return errors.New("supply reason and at least one choice")
	}
	if err := aiprofiles.CheckText("reason", d.Reason); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i := range d.Choices {
		c := &d.Choices[i]
		if !aiprofiles.ValidTask(c.Task) || seen[c.Task] {
			return errors.New("use each valid judgment task once")
		}
		seen[c.Task] = true
		if err := c.validate(); err != nil {
			return fmt.Errorf("choice %d: %w", i+1, err)
		}
	}
	return nil
}

func (c *Choice) selections() []*Selection {
	out := []*Selection{&c.Primary}
	for i := range c.Fallbacks {
		out = append(out, &c.Fallbacks[i])
	}
	return out
}

type exceptionKey struct{ profile, code string }

func (c *Choice) validate() error {
	selected := map[string]bool{}
	for _, s := range c.selections() {
		s.Variant = aiprofiles.NormalizeVariant(s.Variant)
		if err := s.validate(); err != nil {
			return err
		}
		if selected[s.Profile] {
			return errors.New("use a selected profile only once")
		}
		selected[s.Profile] = true
	}
	for _, r := range c.Rejected {
		if err := aiprofiles.CheckText("rejected.profile", r.Profile); err != nil {
			return err
		}
		if err := aiprofiles.CheckText("rejected.reason", r.Reason); err != nil {
			return err
		}
		if !aiprofiles.ValidID(r.Profile) || selected[r.Profile] || r.Reason == "" {
			return errors.New("supply a rejected profile outside the selection and its reason")
		}
	}
	seen := map[exceptionKey]bool{}
	for _, e := range c.Exceptions {
		if err := aiprofiles.CheckText("exceptions.profile", e.Profile); err != nil {
			return err
		}
		if err := aiprofiles.CheckText("exceptions.reason", e.Reason); err != nil {
			return err
		}
		k := exceptionKey{e.Profile, e.Code}
		if !selected[e.Profile] || e.Reason == "" || seen[k] || e.Code != "no-evidence" && e.Code != "restricted-route" {
			return errors.New("supply one exception per selected profile and code with a reason. Use no-evidence or restricted-route")
		}
		seen[k] = true
	}
	return nil
}

func (s Selection) validate() error {
	if err := aiprofiles.CheckText("profile", s.Profile); err != nil {
		return err
	}
	if err := aiprofiles.CheckText("model", s.Model); err != nil {
		return err
	}
	if !aiprofiles.ValidID(s.Profile) {
		return errors.New("invalid selection profile ID. Choose an ID from dot ai models profiles list")
	}
	if s.ProfileChecksum != "" && !aiprofiles.ValidChecksum(s.ProfileChecksum) {
		return errors.New("invalid profile_checksum. Use sha256: followed by 64 lowercase hex digits, or omit profile_checksum to let select fill it from the catalog for a new decision")
	}
	if s.Variant != nil {
		if err := s.Variant.Validate(); err != nil {
			return err
		}
	}
	routes := map[Route]bool{}
	for _, r := range s.Routes {
		if err := aiprofiles.CheckText("routes.gateway", r.Gateway); err != nil {
			return err
		}
		if err := aiprofiles.CheckText("routes.model", r.Model); err != nil {
			return err
		}
		if r.Gateway == "" || r.Model == "" || routes[r] {
			return errors.New("supply each gateway and model pair once")
		}
		routes[r] = true
	}
	runs := map[string]bool{}
	for _, e := range s.Evidence {
		if err := aiprofiles.CheckText("evidence.run", e.Run); err != nil {
			return err
		}
		if !aiprofiles.ValidID(e.Run) || runs[e.Run] || e.Checksum != "" && !aiprofiles.ValidChecksum(e.Checksum) {
			return errors.New("supply each evidence run once with a valid checksum if known")
		}
		runs[e.Run] = true
	}
	return nil
}
