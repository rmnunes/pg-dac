package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/rmnunes/pg-dac/internal/dbconn"
	"github.com/rmnunes/pg-dac/internal/drift"
	"github.com/rmnunes/pg-dac/internal/journal"
	"github.com/rmnunes/pg-dac/internal/source"
)

func newHistoryCmd() *cobra.Command {
	var from, format string
	var limit int
	cmd := &cobra.Command{
		Use:   "history",
		Short: "List the publishes and baselines a database has recorded",
		Long: "Reads the target's deployment journal (pgdac.deployment) and baselines\n" +
			"(pgdac.baseline), newest first: when each publish ran, as whom, from what, how\n" +
			"far it got and how it ended, and which baseline each one recorded. Read-only.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if !source.IsConnString(from) {
				return fmt.Errorf("--from must be a database connection string (got %q)", from)
			}
			conn, err := dbconn.Connect(ctx, from)
			if err != nil {
				return err
			}
			defer conn.Close(ctx)
			deps, err := journal.List(ctx, conn, limit)
			if err != nil {
				return err
			}
			bls, err := drift.List(ctx, conn, limit)
			if err != nil {
				return err
			}
			entries := historyOf(deps, bls)
			if len(entries) > limit {
				entries = entries[:limit]
			}
			w := cmd.OutOrStdout()
			if format == "json" {
				b, err := json.MarshalIndent(entries, "", "  ")
				if err != nil {
					return err
				}
				fmt.Fprintln(w, string(b))
				return nil
			}
			if len(entries) == 0 {
				fmt.Fprintln(w, "No publishes or baselines recorded for this target.")
				return nil
			}
			tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "WHEN\tWHAT\tSTATUS\tDETAIL")
			for _, e := range entries {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.At.Local().Format("2006-01-02 15:04:05"), e.What, e.Status, e.Detail)
			}
			return tw.Flush()
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&from, "from", "", "database connection string")
	fl.IntVar(&limit, "limit", 20, "show at most this many entries")
	fl.StringVar(&format, "format", "text", "output format: text | json")
	_ = cmd.MarkFlagRequired("from")
	return cmd
}

// historyEntry is one line of `history`: a publish or a baseline.
type historyEntry struct {
	At     time.Time `json:"at"`
	What   string    `json:"what"`
	Status string    `json:"status"`
	Detail string    `json:"detail"`
	// Deployment or Baseline carries the record behind the entry.
	Deployment *deploymentJSON  `json:"deployment,omitempty"`
	Baseline   *historyBaseline `json:"baseline,omitempty"`
}

type historyBaseline struct {
	ID           int64  `json:"id"`
	Source       string `json:"source"`
	Generator    string `json:"generator"`
	SHA256       string `json:"sha256"`
	Level        int    `json:"modelLevel"`
	DeploymentID int64  `json:"deploymentId,omitempty"`
}

func historyOf(deps []*journal.Deployment, bls []*drift.Baseline) []historyEntry {
	var out []historyEntry
	for _, d := range deps {
		status := d.Status
		detail := fmt.Sprintf("%s; %d of %d step(s); %s as %s", d.Source, d.Done, d.Total, d.Generator, d.Deployer)
		if d.BaseBaselineID != 0 {
			detail += fmt.Sprintf("; from baseline #%d", d.BaseBaselineID)
		}
		if d.BaselineID != 0 {
			detail += fmt.Sprintf("; recorded baseline #%d", d.BaselineID)
		}
		if d.Error != "" {
			detail += "; error: " + firstLineOf(d.Error)
		}
		out = append(out, historyEntry{At: d.StartedAt, What: fmt.Sprintf("publish #%d", d.ID), Status: status, Detail: detail,
			Deployment: &deploymentJSON{ID: d.ID, StartedAt: d.StartedAt.Format(time.RFC3339), Status: d.Status, Source: d.Source,
				Generator: d.Generator, Deployer: d.Deployer, Done: d.Done, Total: d.Total, Error: d.Error}})
	}
	for _, b := range bls {
		detail := fmt.Sprintf("%s; %s; %s", b.Source, b.Generator, b.SHA256[:12])
		if b.DeploymentID != 0 {
			detail += fmt.Sprintf("; by publish #%d", b.DeploymentID)
		}
		out = append(out, historyEntry{At: b.RecordedAt, What: fmt.Sprintf("baseline #%d", b.ID), Status: "recorded", Detail: detail,
			Baseline: &historyBaseline{ID: b.ID, Source: b.Source, Generator: b.Generator, SHA256: b.SHA256, Level: b.Level, DeploymentID: b.DeploymentID}})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

func firstLineOf(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " ..."
	}
	return s
}
