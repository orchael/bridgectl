// Command telemetry-history-report reuses bridgectl's turn and question
// analyzers against a restricted local Bridge archive export.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/orchael/bridgectl/internal/telemetry"
)

func main() {
	var events, turns, reportPath string
	var since, until string
	flag.StringVar(&events, "events", "", "normalized telemetry_events.jsonl")
	flag.StringVar(&turns, "turns", "", "restricted logical_interaction_turns.jsonl output")
	flag.StringVar(&reportPath, "report", "", "restricted interaction_report.json output")
	flag.StringVar(&since, "since", "", "event-time window start (RFC3339)")
	flag.StringVar(&until, "until", "", "event-time window end (RFC3339)")
	flag.Parse()
	if events == "" || turns == "" || reportPath == "" {
		fail(fmt.Errorf("--events, --turns and --report are required"))
	}
	start, err := time.Parse(time.RFC3339, since)
	if err != nil {
		fail(fmt.Errorf("invalid --since: %w", err))
	}
	end, err := time.Parse(time.RFC3339, until)
	if err != nil || end.Before(start) {
		fail(fmt.Errorf("invalid --until"))
	}
	if err := writeTurns(events, turns); err != nil {
		fail(err)
	}
	report, err := telemetry.BuildReportFromPath(events, telemetry.ReportOptions{Since: start, Until: end, Top: 100})
	if err != nil {
		fail(err)
	}
	if err := atomicJSON(reportPath, report); err != nil {
		fail(err)
	}
	fmt.Printf("turns and question report written under %s\n", filepath.Dir(turns))
}

func writeTurns(eventsPath, path string) error {
	tmp := path + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	a := telemetry.NewInteractionAnalyzer()
	err = telemetry.VisitEvents(eventsPath, func(event telemetry.Event) error {
		for _, turn := range a.Observe(event) {
			if err := enc.Encode(turn); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		for _, turn := range a.Finish() {
			if err = enc.Encode(turn); err != nil {
				break
			}
		}
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func atomicJSON(path string, value any) error {
	tmp := path + ".part"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(value)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
