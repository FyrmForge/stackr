package main

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

const connectorPublicHelp = "explicitly approve unrestricted public internet for the named lifecycle stages (comma-separated)"

// The API requires the exact reviewed permissions, including a distinct
// approval for every stage that asks for unrestricted public internet.
func connectorApprovals(plan map[string]any, public []string) ([]string, error) {
	approved := []string{}
	var requested []string
	for _, item := range asList(plan["permissions"]) {
		name := cell(asMap(item)["name"])
		if suffix, ok := strings.CutPrefix(name, "lifecycle."); ok {
			if stage, ok := strings.CutSuffix(suffix, ".public_internet"); ok {
				requested = append(requested, stage)
			}
		}
		approved = append(approved, name)
	}
	for _, stage := range public {
		if !slices.Contains(requested, stage) {
			return nil, usage("the review does not request public internet for lifecycle stage %q", stage)
		}
	}
	for _, stage := range requested {
		if !slices.Contains(public, stage) {
			return nil, usage("public internet for lifecycle stage %q requires --approve-public-internet %s", stage, stage)
		}
	}
	return approved, nil
}

func (a *app) connectorLifecycleVerbs(base func(*cobra.Command) (string, error), op func(string) string) []*cobra.Command {
	var planOnly bool
	var review string
	var public []string
	uninstall := leaf("uninstall <install>", op("remove")+","+op("remove-plan")+","+op("remove-start"),
		"Remove an installed connector, with a review for lifecycle connectors", exact(1),
		func(c *cobra.Command, args []string) error {
			b, err := base(c)
			if err != nil {
				return err
			}
			path := b + "/" + url.PathEscape(args[0])
			if !planOnly {
				v, err := a.call(GET, path, nil)
				if err != nil {
					return err
				}
				if num(asMap(v)["contract"]) < 2 {
					if review != "" || len(public) != 0 {
						return usage("the review and public internet flags are for lifecycle connectors")
					}
					if err := a.confirm("Uninstall connector " + args[0] + "? It stops and its stored data is deleted."); err != nil {
						return err
					}
					_, err = a.call(DELETE, path, nil)
					return err
				}
			}
			v, err := a.call(POST, path+"/remove-plan", nil)
			if err != nil {
				return err
			}
			plan := asMap(v)
			revision, _ := plan["revision"].(string)
			if revision == "" {
				return fmt.Errorf("the removal plan did not include its review revision")
			}
			if planOnly && a.json {
				return a.show(v)
			}
			a.say("Removal review for %s", plainText(args[0]))
			a.say("  accounts affected: %v", cell(plan["accounts"]))
			for _, item := range asList(plan["permissions"]) {
				p := asMap(item)
				a.say("  asks for %s: %s", cell(p["name"]), plainText(cell(p["words"])))
			}
			a.sayConnectorSteps(plan)
			a.say("Review %s", plainText(revision))
			if planOnly {
				return nil
			}
			if review != "" && review != revision {
				return fmt.Errorf("the removal plan changed; review it again")
			}
			approved, err := connectorApprovals(plan, public)
			if err != nil {
				return err
			}
			if err := a.confirm("Start removal? Cleanup disables the connector, removes its local runtime, and erases its saved credentials."); err != nil {
				return err
			}
			v, err = a.call(POST, path+"/remove", map[string]any{"revision": revision, "approved": approved})
			if err != nil {
				return err
			}
			return a.showConnectorLifecycle(v)
		})
	uninstall.Flags().BoolVar(&planOnly, "plan", false, "show the lifecycle removal review without starting it")
	uninstall.Flags().StringVar(&review, "review", "", "require the revision from an earlier removal review")
	uninstall.Flags().StringSliceVar(&public, "approve-public-internet", nil, connectorPublicHelp)
	return []*cobra.Command{
		uninstall,
		a.connectorRecoveryVerb(base, op, "retry", "Retry the reviewed connector lifecycle step", "Retry this lifecycle step?", false),
		a.connectorRecoveryVerb(base, op, "confirm-step", "Record a verified connector lifecycle step as complete", "Record this step as completed without running it again?", true),
		a.connectorRecoveryVerb(base, op, "resume", "Run another readiness check after verifying external effects", "Run another readiness check after verifying the previous attempt?", true),
		a.connectorRecoveryVerb(base, op, "force-remove", "Remove the local connector and abandon unfinished provider cleanup", "Remove the local runtime and erase saved credentials? Dependent settings are kept. Complete any unfinished provider cleanup separately.", true),
	}
}

func (a *app) connectorRecoveryVerb(base func(*cobra.Command) (string, error), op func(string) string, action, summary, question string, needsEvidence bool) *cobra.Command {
	var run, job, evidence string
	var generation int64
	cmd := leaf(action+" <install>", op("lifecycle-"+action), summary, exact(1),
		func(c *cobra.Command, args []string) error {
			if strings.TrimSpace(run) == "" || generation < 1 {
				return usage("give the reviewed --run and positive --generation from connectors inspect")
			}
			body := map[string]any{"run_id": run, "generation": generation}
			if needsEvidence {
				if strings.TrimSpace(job) == "" {
					return usage("give the reviewed --job from connectors inspect")
				}
				note := strings.TrimSpace(evidence)
				if note == "" || !utf8.ValidString(note) || utf8.RuneCountInString(note) > 512 || strings.ContainsFunc(note, unicode.IsControl) {
					return usage("give short, redacted --evidence with at most 512 characters and no control characters")
				}
				body["job_id"], body["evidence"] = job, note
			}
			b, err := base(c)
			if err != nil {
				return err
			}
			if err := a.confirm(question); err != nil {
				return err
			}
			v, err := a.call(POST, b+"/"+url.PathEscape(args[0])+"/lifecycle/"+action, body)
			if err != nil {
				return err
			}
			return a.showConnectorLifecycle(v)
		})
	cmd.Flags().StringVar(&run, "run", "", "reviewed lifecycle run ID from connectors inspect")
	cmd.Flags().Int64Var(&generation, "generation", 0, "reviewed lifecycle generation from connectors inspect")
	if needsEvidence {
		cmd.Flags().StringVar(&job, "job", "", "reviewed lifecycle job ID from connectors inspect")
		cmd.Flags().StringVar(&evidence, "evidence", "", "short description of what you verified or accepted (exclude credentials)")
	}
	return cmd
}

func (a *app) sayConnectorSteps(plan map[string]any) {
	for _, warning := range asList(plan["warnings"]) {
		a.say("  warning: %s", plainText(cell(warning)))
	}
	for _, item := range asList(plan["steps"]) {
		step := asMap(item)
		a.say("  step: %s", plainText(cell(step["name"])))
		if text, _ := step["description"].(string); text != "" {
			a.say("    %s", plainText(text))
		}
		for _, warning := range asList(step["warnings"]) {
			a.say("    warning: %s", plainText(cell(warning)))
		}
	}
}

func (a *app) showConnectorInstall(v any) error {
	if !a.json {
		a.sayConnectorLifecycle(asMap(asMap(v)["lifecycle"]))
	}
	return a.show(v, installCols...)
}

func (a *app) showConnectorLifecycle(v any) error {
	if a.json {
		return a.show(v)
	}
	a.sayConnectorLifecycle(asMap(v))
	return nil
}

func (a *app) sayConnectorLifecycle(state map[string]any) {
	if state == nil {
		return
	}
	a.say("%s: %s", cell(state["stage"]), plainText(cell(state["status_text"])))
	a.say("  run %s, generation %s, job %s", cell(state["run_id"]), cell(state["generation"]), cell(state["job_id"]))
	if step, _ := state["step_name"].(string); step != "" {
		a.say("  %s (attempt %s, %s)", plainText(step), cell(state["attempt"]), cell(state["attempt_status"]))
	}
	if failure, _ := state["error"].(string); failure != "" {
		a.say("  %s", plainText(failure))
	}
	for _, action := range []struct{ flag, name string }{
		{"can_retry", "retry"}, {"can_confirm", "confirm-step"}, {"can_resume", "resume"}, {"can_force_remove", "force-remove"},
	} {
		if state[action.flag] == true {
			a.say("  available: %s", action.name)
		}
	}
}
