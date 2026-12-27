package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aidecisions"
	"github.com/STAIxBWLB/dotfiles/internal/aigateway"
	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
	"github.com/STAIxBWLB/dotfiles/internal/config"
)

// recommendRefreshLimit is the time that all gateway checks have together.
var recommendRefreshLimit = 30 * time.Second

func newAIRecommendCmd() *cobra.Command {
	var f aiprofiles.Filters
	var contextTokens, concurrency int64
	var first, rate float64
	var asJSON, refresh bool
	cmd := &cobra.Command{
		Use:     "recommend --task <task>",
		Short:   "Recommend a model from stored profiles for a task",
		PreRunE: resolveAIStoreHome,
		Long: `Filter current profiles by task, capabilities and configured routes.
Rank by task role, fit, judgment specificity, date and profile ID.
Without --refresh this reads local records only and does not check health.
With --refresh it then asks the gateways of the listed candidates for their
health and listed models. That adds notes and never changes the recommendation
or order.
A listed model may still not answer. Use dot ai models --probe to test that.
With --scope the current decision of that scope takes the place of stored
roles for the whole answer; without --scope the decision store is not read.
Exit 1 if no profile qualifies, with --scope if none of the profiles selected
by the decision does, or if the request is refused. Only a refusal prints no
report.`,
		Example: "dot ai models recommend --task coding --locality local --tools",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			if !flags.Changed("as-of") {
				f.AsOf = time.Now().UTC().Format(time.DateOnly)
			}
			if flags.Changed("min-context") {
				f.MinContext = &contextTokens
			}
			if flags.Changed("concurrency") {
				f.Concurrency = &concurrency
			}
			if flags.Changed("max-first-output") {
				f.MaxFirstOutput = &first
			}
			if flags.Changed("min-output-rate") {
				f.MinOutputRate = &rate
			}
			if flags.Changed("gateway") && f.Gateway == "" {
				return errors.New("supply a configured name for --gateway")
			}
			if flags.Changed("locality") && f.Locality == "" {
				return errors.New("use local or cloud for --locality")
			}
			if flags.Changed("scope") && f.Scope == "" {
				return errors.New("supply a scope name for --scope")
			}
			// Refuse what no decision can hold, without repeating the value.
			if f.Scope != "" && (aiprofiles.CheckText("scope", f.Scope) != nil || !aiprofiles.ValidID(f.Scope)) {
				return errors.New("invalid value for --scope. Use a scope from dot ai eval decisions list")
			}
			settings, err := gatewaySettingsForCmd(cmd)
			if err != nil {
				return err
			}
			var reported []aiprofiles.ProfileReport
			readCatalog := func() error {
				profiles, err := aiModelProfileCatalog(cmd).List()
				if err == nil {
					reported = profilesWithEvidence(cmd, aiprofiles.Report(profiles))
				}
				return err
			}
			var report aiprofiles.Recommendation
			if f.Scope != "" {
				if !aiprofiles.ValidTask(f.Task) {
					return errors.New("supply --task with one of coding, bug-fix, review, long-context, general")
				}
				decision, err := currentDecision(aidecisions.Store{Home: homeFromCmd(cmd)}, f.Scope, readCatalog)
				if err != nil {
					return err
				}
				choice, ref, err := scopedChoice(decision, f, reported)
				if err != nil {
					return err
				}
				report, err = aiprofiles.RecommendScoped(reported, slices.Collect(maps.Keys(settings.Entries)), f, choice)
				if err != nil {
					return err
				}
				report.Decision = &ref
			} else {
				if err := readCatalog(); err != nil {
					return err
				}
				report, err = aiprofiles.Recommend(reported, slices.Collect(maps.Keys(settings.Entries)), f)
				if err != nil {
					return err
				}
			}
			if refresh {
				if err := refreshAvailability(cmd, settings, &report); err != nil {
					return err
				}
			}
			if asJSON {
				err = json.NewEncoder(cmd.OutOrStdout()).Encode(report)
			} else {
				err = printRecommendation(cmd.OutOrStdout(), report)
			}
			if err != nil {
				return errors.New("cannot write the recommendation. Check the output destination")
			}
			if report.Recommended == "" {
				msg := "no eligible model profile. Check the exclusions and requested filters"
				if len(reported) == 0 {
					msg = "empty catalog. Run dot ai models profiles import FILE"
				}
				if report.Decision != nil {
					scoped := "no profile selected by the current decision " + report.Decision.ID + " qualifies"
					if len(reported) == 0 {
						msg = scoped + ": " + msg
					} else {
						msg = scoped + ". Check dot ai eval decisions show " + report.Decision.ID + ", the exclusions and the requested filters"
					}
				}
				return &ExitCodeError{Code: 1, Err: errors.New(msg)}
			}
			return nil
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&f.Task, "task", "", "required task (coding, bug-fix, review, long-context or general)")
	flags.BoolVar(&f.Tools, "tools", false, "require declared tool support")
	flags.BoolVar(&f.Streaming, "streaming", false, "require declared streaming support")
	flags.StringArrayVar(&f.Input, "input-modality", nil, "require an input modality (text, image, audio or video, repeatable)")
	flags.StringArrayVar(&f.Output, "output-modality", nil, "require an output modality (text, image, audio or video, repeatable)")
	flags.Int64Var(&contextTokens, "min-context", 0, "minimum declared context in tokens")
	flags.StringVar(&f.Locality, "locality", "", "require local or cloud (local also requires local or no route fallback)")
	flags.BoolVar(&f.NoFallback, "no-fallback", false, "require routes without fallback and omit fallback order")
	flags.StringVar(&f.Gateway, "gateway", "", "require a route on this configured gateway")
	flags.BoolVar(&f.AllowRestricted, "allow-restricted", false, "include restricted routes")
	flags.Int64Var(&concurrency, "concurrency", 0, "minimum measured concurrency for timing observations")
	flags.Float64Var(&first, "max-first-output", 0, "maximum measured seconds to first output")
	flags.Float64Var(&rate, "min-output-rate", 0, "minimum measured output tokens per second")
	flags.IntVar(&f.MaxAge, "max-age", 90, "maximum age in days for measurements used by filters")
	flags.StringVar(&f.AsOf, "as-of", "", "reference date YYYY-MM-DD (default today in UTC)")
	flags.IntVar(&f.Limit, "limit", 5, "maximum candidates to list (1-20)")
	flags.StringVar(&f.Scope, "scope", "", "use the current decision of this scope instead of stored roles")
	flags.BoolVar(&refresh, "refresh", false, "ask the gateways of the listed candidates for health and listed models")
	flags.BoolVar(&asJSON, "json", false, "emit a dot.ai.models.recommend/v1 JSON report")
	return cmd
}

// scopedChoice converts the choice of a decision for the task into plain data.
func scopedChoice(entry aidecisions.Entry, f aiprofiles.Filters, reported []aiprofiles.ProfileReport) (aiprofiles.ScopeChoice, aiprofiles.DecisionReference, error) {
	for _, choice := range entry.Decision.Choices {
		if choice.Task != f.Task {
			continue
		}
		convert := func(s aidecisions.Selection) aiprofiles.ScopeSelection {
			out := aiprofiles.ScopeSelection{Profile: s.Profile, ProfileChecksum: s.ProfileChecksum}
			for _, r := range s.Routes {
				out.Routes = append(out.Routes, aiprofiles.ScopeRoute{Gateway: r.Gateway, Model: r.Model})
			}
			return out
		}
		scoped := aiprofiles.ScopeChoice{DecisionID: entry.ID, Primary: convert(choice.Primary)}
		for _, fb := range choice.Fallbacks {
			scoped.Fallbacks = append(scoped.Fallbacks, convert(fb))
		}
		for _, r := range choice.Rejected {
			scoped.Rejected = append(scoped.Rejected, r.Profile)
		}
		return scoped, aiprofiles.DecisionReferenceFor(entry.ID, entry.Scope, entry.Checksum, entry.DecidedAt, scoped, reported), nil
	}
	return aiprofiles.ScopeChoice{}, aiprofiles.DecisionReference{}, fmt.Errorf("current decision %s has no choice for task %s. Record a new decision for the task", entry.ID, f.Task)
}

type decisionReader interface {
	List() (aidecisions.Report, error)
	Show(id string) (aidecisions.Report, error)
}

// currentDecision finds the current decision of a scope and reads its choices.
// A historical decision never counts, and each refusal has its own message.
// These are two reads of the store, so the second must show the same decision.
// between reads the catalog: whatever is recorded meanwhile, the profiles are
// then never older than the decision that is returned.
func currentDecision(store decisionReader, scope string, between func() error) (aidecisions.Entry, error) {
	list, err := store.List()
	if err != nil {
		return aidecisions.Entry{}, errors.New("cannot read the decision store. Check decisions list and the store permissions")
	}
	i := slices.IndexFunc(list.Decisions, func(e aidecisions.Entry) bool {
		return e.Scope == scope && e.Current && !e.Historical
	})
	if i < 0 {
		return aidecisions.Entry{}, fmt.Errorf("no current decision for scope %s. Record one with dot ai eval select", scope)
	}
	found := list.Decisions[i]
	if err := between(); err != nil {
		return aidecisions.Entry{}, err
	}
	shown, err := store.Show(found.ID)
	if err != nil || len(shown.Decisions) == 0 || shown.Decisions[0].Decision == nil {
		return aidecisions.Entry{}, errors.New("cannot read the current decision. Check decisions show and the store permissions")
	}
	entry := shown.Decisions[0]
	if !entry.Current || entry.Historical || entry.Scope != scope || entry.Checksum != found.Checksum {
		return aidecisions.Entry{}, errors.New("the decision store changed while it was read. Run the command again")
	}
	return entry, nil
}

// refreshAvailability asks each gateway in the routes of the listed candidates
// and notes the answers in r. It changes nothing else in r.
func refreshAvailability(cmd *cobra.Command, settings config.GatewaysConfig, r *aiprofiles.Recommendation) error {
	requested := map[string][]string{}
	for _, c := range r.Candidates {
		for _, route := range c.Routes {
			requested[route.Gateway] = append(requested[route.Gateway], route.Model)
		}
	}
	names := slices.Sorted(maps.Keys(requested))
	r.AvailabilitySource, r.Availability = "gateway-listing", []aiprofiles.GatewayAvailability{}
	m := aigateway.New(homeFromCmd(cmd), runtime.GOOS, homeOverrideFrom(cmd) != "")
	end := time.Now().Add(recommendRefreshLimit)
	for i, name := range names {
		// Share the time left, so that a slow gateway leaves some to the others.
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Until(end)/time.Duration(len(names)-i))
		got := m.CheckAvailability(ctx, aigateway.Target{Name: name, Entry: settings.Entries[name]})
		cancel()
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		g := aiprofiles.GatewayAvailability{
			Gateway: name, CheckedAt: time.Now().UTC().Format(time.RFC3339),
			Health: got.Health, Listing: got.Listing, Detail: got.Detail,
		}
		slices.Sort(requested[name])
		for _, model := range slices.Compact(requested[name]) {
			answer := aiprofiles.ModelAvailability{Model: model}
			if got.Listing == aigateway.ListingRead {
				listed := got.Listed[model]
				answer.Listed = &listed
			}
			g.Models = append(g.Models, answer)
		}
		r.Availability = append(r.Availability, g)
	}
	return nil
}

func availabilityText(list []aiprofiles.GatewayAvailability) string {
	var b strings.Builder
	b.WriteString("Gateway checks (notes only, the recommendation comes from stored records):\n")
	if len(list) == 0 {
		b.WriteString("  no candidate route to check\n")
	}
	for _, g := range list {
		fmt.Fprintf(&b, "  gateway %s: health %s, listing %s, checked %s\n", evalCell(g.Gateway), g.Health, g.Listing, g.CheckedAt)
		if g.Detail != "" {
			fmt.Fprintf(&b, "    %s\n", evalCell(g.Detail))
		}
		for _, model := range g.Models {
			state := "listing unknown"
			if model.Listed != nil && *model.Listed {
				state = "listed"
			} else if model.Listed != nil {
				state = "not listed"
			}
			fmt.Fprintf(&b, "    model %s: %s\n", evalCell(model.Model), state)
		}
	}
	b.WriteString("  Listed does not mean that the model answers. Run dot ai models --probe to test that.\n")
	return b.String()
}

func printRecommendation(w io.Writer, r aiprofiles.Recommendation) error {
	var b strings.Builder
	request, err := json.Marshal(r.Request)
	if err != nil {
		return err
	}
	fmt.Fprintf(&b, "Recommended: %s\n", evalCell(r.Recommended))
	if r.Decision != nil {
		fmt.Fprintf(&b, "Decision: %s scope %s checksum %s decided %s\n", evalCell(r.Decision.ID), evalCell(r.Decision.Scope), evalCell(r.Decision.Checksum), evalCell(r.Decision.DecidedAt))
		for _, s := range r.Decision.Selected {
			fmt.Fprintf(&b, "  %s role %s order %s status %s\n", evalCell(s.Profile), evalCell(s.Role), intPtrText(s.Order), evalCell(s.Status))
			// Said here because the list of exclusions is cut at 20.
			if s.Status != "current" {
				b.WriteString("    Record a new decision that names the current profile.\n")
			}
		}
	}
	if r.CandidatesTotal+r.ExcludedTotal+r.SupersededLeftOut == 0 {
		b.WriteString("Empty catalog. Run dot ai models profiles import FILE.\n")
	}
	if r.Availability == nil {
		b.WriteString("Current health was not checked. ")
	}
	fmt.Fprintf(&b, "As of %s, maximum age %d days.\nRequest: %s\nCatalog: %s\n", r.AsOf, r.MaxAge, request, r.CatalogSHA256)
	if r.Availability != nil {
		b.WriteString(availabilityText(r.Availability))
	}
	reasons := func(list []aiprofiles.Reason) {
		for _, reason := range list {
			fmt.Fprintf(&b, "  %s", reason.Code)
			if reason.Filter != "" {
				fmt.Fprintf(&b, " --%s", reason.Filter)
			}
			if route := reason.Route; route != nil {
				fmt.Fprintf(&b, " (gateway %s, model %s, fallback %s, restricted %t)", evalCell(route.Gateway), evalCell(route.Model), evalCell(route.Fallback), route.Restricted)
			}
			fmt.Fprintf(&b, ": %s\n", reason.Detail)
		}
	}
	evidence := func(s aiprofiles.ItemStatus, list []aiprofiles.EvidenceReport) {
		fmt.Fprintf(&b, " (stale %t", s.Stale)
		if s.Truncated {
			b.WriteString(", truncated")
		}
		fmt.Fprintf(&b, ", evidence %d of %d)\n", len(list), max(len(list), s.EvidenceTotal))
		for _, e := range list {
			fmt.Fprintf(&b, "    %s %s\n", evidenceText(e.Evidence), e.Status)
		}
	}
	fmt.Fprintf(&b, "Candidates: %d of %d\n", len(r.Candidates), r.CandidatesTotal)
	for _, c := range r.Candidates {
		fmt.Fprintf(&b, "%s (%s), aliases %s, role %s, order %s\n", evalCell(c.ID), evalCell(c.Model), profileListText(c.Aliases), evalCell(c.Role), intPtrText(c.Order))
		b.WriteString(profileRoutingText(aiprofiles.Profile{Routes: c.Routes}))
		if p := c.Provenance; p != nil {
			fmt.Fprintf(&b, "  source: %s %s %s\n", evalCell(p.SourceName), evalCell(p.SourceSHA256), evalCell(p.ImportedAt))
		}
		reasons(c.Reasons)
		fmt.Fprintf(&b, "  caveats: %s\n", profileListText(c.Caveats))
		j := c.Judgment
		fmt.Fprintf(&b, "  judgment: %s %s %s, reason: %s", j.Task, j.Fit, j.Date, evalCell(j.Reason))
		evidence(j.ItemStatus, j.Evidence)
		fmt.Fprintf(&b, "  observations: %d of %d\n", len(c.Observations), max(len(c.Observations), c.ObservationsTotal))
		for _, o := range c.Observations {
			fmt.Fprintf(&b, "    %s %s %s %s, concurrency %s, scope %s", o.Metric, observationValue(o.Observation), o.State, evalCell(o.ObservedAt), intPtrText(o.Concurrency), evalCell(o.Scope))
			evidence(o.ItemStatus, o.Evidence)
		}
		fmt.Fprintf(&b, "  limitations: %d of %d\n", len(c.Limitations), max(len(c.Limitations), c.LimitationsTotal))
		for _, l := range c.Limitations {
			fmt.Fprintf(&b, "    %s %s", evalCell(l.Date), evalCell(l.Text))
			evidence(l.ItemStatus, l.Evidence)
		}
	}
	fmt.Fprintf(&b, "Fallback order: %s\nAlternatives: %s\nSuperseded left out: %d\nExcluded: %d of %d\n", profileListText(r.FallbackOrder), profileListText(r.Alternatives), r.SupersededLeftOut, len(r.Excluded), r.ExcludedTotal)
	for _, e := range r.Excluded {
		fmt.Fprintf(&b, "%s (%s)\n", evalCell(e.ID), evalCell(e.Model))
		reasons(e.Reasons)
	}
	_, err = io.WriteString(w, b.String())
	return err
}
