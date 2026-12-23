package aidecisions

import (
	"cmp"
	"errors"
	"slices"

	"github.com/STAIxBWLB/dotfiles/internal/aieval"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

type Reference struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status string `json:"status"`
}

type SelectReport struct {
	Schema     string      `json:"schema"`
	DryRun     bool        `json:"dry_run"`
	Historical bool        `json:"historical"`
	ID         string      `json:"id"`
	Scope      string      `json:"scope"`
	Outcome    string      `json:"outcome"`
	Reason     string      `json:"reason,omitempty"`
	Checksum   string      `json:"checksum"`
	References []Reference `json:"references"`
}

type Report struct {
	Schema             string  `json:"schema"`
	AvailabilitySource string  `json:"availability_source"`
	Decisions          []Entry `json:"decisions"`
}

type Entry struct {
	ID           string      `json:"id"`
	Scope        string      `json:"scope"`
	Checksum     string      `json:"checksum"`
	DecidedAt    string      `json:"decided_at"`
	RecordedAt   string      `json:"recorded_at"`
	Historical   bool        `json:"historical"`
	Current      bool        `json:"current"`
	Supersedes   string      `json:"supersedes"`
	SupersededBy string      `json:"superseded_by"`
	References   []Reference `json:"references"`
	Choices      []Summary   `json:"choices,omitempty"`
	Decision     *Decision   `json:"decision,omitempty"`
}

type Summary struct {
	Task      string   `json:"task"`
	Primary   string   `json:"primary"`
	Fallbacks []string `json:"fallbacks"`
}

type lookup struct {
	profiles map[string]aiprofiles.Profile
	replaced map[string]bool
	runs     map[string]string
	readable bool
}

func (s Store) lookup() lookup {
	runs, err := aieval.NewStore(s.Home).AcceptedChecksums()
	l := s.profileLookup()
	l.runs, l.readable = runs, err == nil
	return l
}

func (s Store) profileLookup() lookup {
	l := lookup{replaced: map[string]bool{}}
	ps, err := aiprofiles.NewCatalog(s.Home).List()
	if err == nil {
		l.profiles = map[string]aiprofiles.Profile{}
		for _, p := range ps {
			l.profiles[p.ID] = p
			l.replaced[p.Supersedes] = true
		}
	}
	return l
}

func (l lookup) profileStatus(id, sum string, rejected bool) string {
	p, ok := l.profiles[id]
	switch {
	case l.profiles == nil:
		return "unreadable"
	case !ok:
		return "missing"
	case !rejected && sum == "":
		return "unverified"
	}
	if !rejected {
		digest, err := aiprofiles.ProfileDigest(p)
		if err != nil {
			return "unreadable"
		}
		if sum != digest {
			return "changed"
		}
	}
	if l.replaced[id] {
		return "superseded"
	}
	return "current"
}

func (l lookup) references(d Decision, c chain, onlyIssues bool) []Reference {
	out := []Reference{}
	add := func(kind, id, status string) {
		if onlyIssues && (status == "current" || status == "available") {
			return
		}
		out = append(out, Reference{kind, id, status})
	}
	if d.Supersedes != "" {
		status := "missing"
		if _, ok := c.byID[d.Supersedes]; ok {
			status = "available"
		}
		add("decision", d.Supersedes, status)
	}
	for _, choice := range d.Choices {
		for _, v := range choice.selections() {
			add("profile", v.Profile, l.profileStatus(v.Profile, v.ProfileChecksum, false))
			for _, e := range v.Evidence {
				status := string(aiprofiles.EvidenceStatuses(l.runs, l.readable, []aiprofiles.Evidence{{Run: e.Run, Checksum: e.Checksum}})[0])
				if l.readable && l.runs[e.Run] == "" {
					status = "missing"
				} else if l.readable && e.Checksum == "" {
					status = "unverified"
				}
				add("run", e.Run, status)
			}
		}
		for _, r := range choice.Rejected {
			add("profile", r.Profile, l.profileStatus(r.Profile, "", true))
		}
	}
	return out
}

func (s Store) List() (Report, error) { return s.report("") }

func (s Store) Show(id string) (Report, error) {
	if !aiprofiles.ValidID(id) {
		return Report{}, errors.New("invalid decision ID. Use decisions list")
	}
	return s.report(id)
}

func (s Store) report(id string) (Report, error) {
	out := Report{"dot.ai.decisions/v1", "not-checked", []Entry{}}
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(false)
	if err != nil {
		return out, err
	}
	doc, c, err := load(dir)
	if err != nil {
		return out, err
	}
	l := s.lookup()
	for _, r := range doc.Records {
		d := r.Decision
		if id != "" && id != d.ID {
			continue
		}
		e := Entry{
			ID: d.ID, Scope: d.Scope, Checksum: r.Checksum,
			DecidedAt: d.DecidedAt, RecordedAt: r.RecordedAt,
			Historical: *r.Historical, Current: c.current[d.Scope] == d.ID,
			Supersedes: d.Supersedes, SupersededBy: c.successor[d.ID],
			References: l.references(d, c, false),
		}
		if id != "" {
			e.Decision = &d
		} else {
			for _, choice := range d.Choices {
				row := Summary{choice.Task, choice.Primary.Profile, []string{}}
				for _, v := range choice.Fallbacks {
					row.Fallbacks = append(row.Fallbacks, v.Profile)
				}
				e.Choices = append(e.Choices, row)
			}
		}
		out.Decisions = append(out.Decisions, e)
	}
	if id != "" && len(out.Decisions) == 0 {
		return out, errors.New("unknown decision ID. Use decisions list")
	}
	slices.SortFunc(out.Decisions, func(a, b Entry) int { return cmp.Or(cmp.Compare(a.Scope, b.Scope), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

// ForAdoption checks only selected profiles. Rejected profiles and the
// availability of trial evidence do not determine deployment eligibility.
func (s Store) ForAdoption(id string, observe bool) (Entry, error) {
	dir, err := aiprofiles.NewCatalog(s.Home).StateDir(false)
	if err != nil {
		return Entry{}, errors.New("cannot open decision store. Check permissions")
	}
	_, c, err := load(dir)
	if err != nil {
		return Entry{}, errors.New("cannot read decisions. Check decisions list and the store permissions")
	}
	r, ok := c.byID[id]
	if !ok {
		return Entry{}, errors.New("unknown decision. Use decisions list")
	}
	d := r.Decision
	if !observe {
		if *r.Historical || c.current[d.Scope] != id {
			return Entry{}, errors.New("decision is not current. Choose the current decision or use --observe")
		}
		l := s.profileLookup()
		for _, choice := range d.Choices {
			for _, v := range choice.selections() {
				if l.profileStatus(v.Profile, v.ProfileChecksum, false) != "current" {
					return Entry{}, errors.New("selected profile is not current. Review decisions show or use --observe")
				}
			}
		}
	}
	return Entry{ID: id, Checksum: r.Checksum, Decision: &d}, nil
}
