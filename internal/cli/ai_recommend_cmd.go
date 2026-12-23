package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/STAIxBWLB/dotfiles/internal/aiprofiles"
)

func newAIRecommendCmd() *cobra.Command {
	var f aiprofiles.Filters
	var contextTokens, concurrency int64
	var first, rate float64
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "recommend --task <task>",
		Short: "Recommend a model from stored profiles for a task",
		Long: `Filter current profiles by task, capabilities and configured routes.
Rank by task role, fit, judgment specificity, date and profile ID.
This reads local records only. It does not check current health.
Exit 1 if no profile qualifies or the request is refused.`,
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
			settings, err := gatewaySettingsForCmd(cmd)
			if err != nil {
				return err
			}
			profiles, err := aiModelProfileCatalog(cmd).List()
			if err != nil {
				return err
			}
			report, err := aiprofiles.Recommend(profilesWithEvidence(cmd, aiprofiles.Report(profiles)), slices.Collect(maps.Keys(settings.Entries)), f)
			if err != nil {
				return err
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
				if len(profiles) == 0 {
					msg = "empty catalog. Run dot ai models profiles import FILE"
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
	flags.BoolVar(&asJSON, "json", false, "emit a dot.ai.models.recommend/v1 JSON report")
	return cmd
}

func printRecommendation(w io.Writer, r aiprofiles.Recommendation) error {
	var b strings.Builder
	request, err := json.Marshal(r.Request)
	if err != nil {
		return err
	}
	fmt.Fprintf(&b, "Recommended: %s\n", evalCell(r.Recommended))
	if r.CandidatesTotal+r.ExcludedTotal+r.SupersededLeftOut == 0 {
		b.WriteString("Empty catalog. Run dot ai models profiles import FILE.\n")
	}
	fmt.Fprintf(&b, "Current health was not checked. As of %s, maximum age %d days.\nRequest: %s\nCatalog: %s\n", r.AsOf, r.MaxAge, request, r.CatalogSHA256)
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
