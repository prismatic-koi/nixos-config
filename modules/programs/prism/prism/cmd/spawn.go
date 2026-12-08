package cmd

// prism spawn — create a new timestamped worktree from the current (or named)
// repo and switch to it immediately. Bound to prefix+a.
//
// Flags:
//
//	--branch <name>              use a specific branch name instead of a timestamp
//	--pr <number>                check out the branch for a given PR number
//	--repo <name>                repo shorthand name or absolute path (default: inferred from current pane)
//	--prompt <text>              pass an initial prompt to the agent on launch
//	--prompt-file <path>         read the initial prompt from a file
//	--agent <name>               agent to use (default: "coordinator" on main, "worker" otherwise)
//	--profile <name>             model profile to use from ~/.config/prism/profiles.json
//	--model <name>               model identifier override (overrides profile's primary model)
//	--variant <name>             model variant override (overrides all agents' variant)
//	--provider <name>            routing provider override (overrides the profile slot's provider; pi harness only)
//	--model-override role=model  per-role model override (repeatable); overrides --model for that role
//	--isolation <mode>           isolation mode: bwrap, sandbox-exec, or host (default: from config.json)
//	--harness <name>             agent harness to use (default: "pi")

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/prismatic-koi/prism/internal/config"
	"github.com/prismatic-koi/prism/internal/container"
	"github.com/prismatic-koi/prism/internal/db"
	"github.com/prismatic-koi/prism/internal/forge"
	"github.com/prismatic-koi/prism/internal/git"
	"github.com/prismatic-koi/prism/internal/gitlab"
	"github.com/prismatic-koi/prism/internal/harness"
	_ "github.com/prismatic-koi/prism/internal/harness/pi"
	"github.com/prismatic-koi/prism/internal/proglog"
	"github.com/prismatic-koi/prism/internal/promptdelivery"
	"github.com/prismatic-koi/prism/internal/session"
	"github.com/prismatic-koi/prism/internal/sessionname"
	"github.com/prismatic-koi/prism/internal/skills"
	"github.com/prismatic-koi/prism/internal/tmux"
)

// proxySpawn forwards a spawn request to the host-API sidecar when running
// inside a container (PRISM_HOST_API is set). It reads the same flags as
// runSpawn and POSTs them to /spawn, then prints the returned session name.
//
// The "repo" field is forwarded only when the user explicitly set --repo
// (cmd.Flags().Changed("repo")), mirroring the isolationChanged
// pattern below. When unset, the field is omitted entirely
// and the sidecar derives the repo from its own session name, so a client
// running inside a container where PRISM_BARE_ROOT is a mount-path name
// (e.g. "/prism-git") does not need to supply the correct repo name. When
// set, the host-side prism spawn resolves the forwarded value through the
// same resolveRepo path the direct (host-shell) CLI uses, so an
// unresolvable value errors instead of silently falling back to the
// caller's own repo.
//
// The "isolation" field forwards the --isolation flag value when explicitly
// set. Validation of unknown values happens client-side here so the error
// surfaces immediately at the proxy boundary with the same error message
// shape as the direct (host-shell) path. Without this, a coordinator running
// inside a container silently drops --isolation host (or any other valid
// value) because the proxy never reads the flag — the sidecar falls back to
// its default mode and the user only notices by reading the sidecar log line.
func proxySpawn(apiURL string, cmd *cobra.Command) error {
	branchFlag, _ := cmd.Flags().GetString("branch")
	prFlag, _ := cmd.Flags().GetString("pr")
	repoFlag, _ := cmd.Flags().GetString("repo")
	agentFlag, _ := cmd.Flags().GetString("agent")
	profileFlag, _ := cmd.Flags().GetString("profile")
	abtestFlag, _ := cmd.Flags().GetStringArray("abtest")
	modelFlag, _ := cmd.Flags().GetString("model")
	variantFlag, _ := cmd.Flags().GetString("variant")
	providerFlag, _ := cmd.Flags().GetString("provider")
	harnessFlag, _ := cmd.Flags().GetString("harness")
	ignoreConcurrencyCapFlag, _ := cmd.Flags().GetBool("ignore-concurrency-cap")
	overBudgetReason, err := overBudgetFlag(cmd)
	if err != nil {
		return err
	}
	isolationFlag, _ := cmd.Flags().GetString("isolation")
	modelOverrideFlag, _ := cmd.Flags().GetStringArray("model-override")
	reuseFlag, _ := cmd.Flags().GetBool("reuse")

	repoChanged := cmd.Flags().Changed("repo")
	isolationChanged := cmd.Flags().Changed("isolation")

	// Validate --isolation client-side so unknown values fail fast with the
	// same error message as the direct path. The platform guards in
	// resolveIsolationMode (bwrap on non-Linux, sandbox-exec on non-Darwin)
	// are intentionally NOT applied here: the proxy is running inside a
	// container, but the spawned session lands on the host, so the host's
	// platform — not the proxy's — is what matters. The host-side prism spawn
	// re-runs resolveIsolationMode and will reject an incompatible mode there.
	if isolationChanged {
		if !config.IsValidIsolationMode(isolationFlag) {
			valid := make([]string, len(config.ValidIsolationModes))
			for i, m := range config.ValidIsolationModes {
				valid[i] = string(m)
			}
			return fmt.Errorf("unknown isolation mode %q; valid values: %s", isolationFlag, strings.Join(valid, ", "))
		}
	}

	// --abtest and --profile are mutually exclusive — enforce client-side for
	// fast feedback before the round-trip to the host API.
	if len(abtestFlag) > 0 && cmd.Flags().Changed("profile") {
		return fmt.Errorf("--abtest and --profile are mutually exclusive")
	}
	// --provider carries the same restrictions as on the direct path. Both
	// are validated client-side so the error surfaces at the proxy boundary
	// with the same wording as the host-shell path, matching the --isolation
	// precedent above.
	if err := validateProviderFlag(providerFlag, harnessFlag, len(abtestFlag) > 0); err != nil {
		return err
	}
	// Validate --abtest count early: we only allow 0 or 2 values.
	if len(abtestFlag) == 1 || len(abtestFlag) > 2 {
		return fmt.Errorf("--abtest requires exactly two profile names (got %d)", len(abtestFlag))
	}

	// --pr and --branch are mutually exclusive. --pr is NOT resolved to a
	// branch client-side here — the raw PR number is forwarded as "pr" to the
	// host API, and the host-side prism spawn resolves it via its own
	// resolveBranch/PRBranch path (FetchRemote + CreateWorktree tracking
	// origin/<real-head>). Resolving client-side and forwarding only a branch
	// name loses the PR's real head ref whenever it contains a slash: the
	// host-side resolveBranch runs it through git.SanitiseBranch ("/" → "-"),
	// finds no matching local or origin branch, and forks a new branch from
	// the default branch instead of checking out the PR's commits.
	if prFlag != "" && branchFlag != "" {
		return fmt.Errorf("--pr and --branch are mutually exclusive")
	}

	promptFlag, err := resolvePrompt(cmd)
	if err != nil {
		return err
	}
	// Keybind carve-out. The tmux Prefix+a keybind invokes `prism spawn
	// --attach` with no --prompt because the operator types the initial
	// prompt to the live agent after the popup attaches.
	//
	// The keybind sets a dedicated sentinel PRISM_KEYBIND_SPAWN=1 that no
	// sandbox injects, so the discriminator is a single env-var check on both
	// the host and proxy paths. PRISM_SPAWN_PATH must NOT be used for this:
	// every sandbox sets it unconditionally as a working-directory hint (see
	// internal/sandboxenv/sandboxenv.go), so it cannot distinguish a keybind
	// spawn from an ordinary container worker spawn.
	fromKeybind := os.Getenv("PRISM_KEYBIND_SPAWN") != ""
	// Reject an empty prompt at the operator boundary. Without this, an empty
	// --prompt-file, --prompt "", or empty stdin produces a session that is
	// created successfully on every observable surface but never receives a
	// prompt and sits idle forever. The host-API /spawn handler has a
	// defence-in-depth check too, so this surfaces the error in the caller's
	// stderr instead of an HTTP 400.
	// PR carve-out: an empty prompt is also legitimate when --pr is set — the
	// host-side runSpawn injects read-only guidance into the prompt itself
	// (see the withPRReadOnlyGuidance call site below), so this client-side
	// check must not reject it. The host-API check carries the matching
	// carve-out.
	if promptFlag == "" && !fromKeybind && prFlag == "" {
		return emptyPromptError(cmd, "prism spawn")
	}

	harnessChanged := cmd.Flags().Changed("harness")

	// Abtest path: POST with abtest field and parse two session names from response.
	if len(abtestFlag) == 2 {
		var resp struct {
			SessionNames []string `json:"session_names"`
			// Warning carries the sidecar's prism-binary staleness diagnostic,
			// set only when the sidecar that handled this spawn launched from a
			// binary a switch has since replaced. Empty in the common case —
			// the field is simply absent from the JSON then.
			Warning     string `json:"warning"`
			SpawnBudget string `json:"spawn_budget"`
		}
		body := map[string]any{
			"prompt":                 promptFlag,
			"agent":                  agentFlag,
			"model":                  modelFlag,
			"variant":                variantFlag,
			"ignore_concurrency_cap": ignoreConcurrencyCapFlag,
			"over_budget":            overBudgetReason,
			"abtest":                 abtestFlag,
		}
		// Unreachable in practice — validateProviderFlag above rejects
		// --provider alongside --abtest — but forwarding keeps the two body
		// builders symmetric if that rule is ever relaxed.
		if providerFlag != "" {
			body["provider"] = providerFlag
		}
		// See the non-abtest body construction below for why --pr is forwarded
		// as "pr" rather than resolved to a branch client-side.
		if prFlag != "" {
			body["pr"] = prFlag
		} else {
			body["branch"] = branchFlag
		}
		// Forward the keybind discriminator so the host-side /spawn handler
		// permits an empty prompt on this request. The handler still rejects
		// empty prompts from arbitrary HTTP callers that omit this field.
		if fromKeybind {
			body["from_keybind"] = true
		}
		// Only forward "harness" when explicitly set. When absent, the host-side
		// spawn derives the harness from the profile slot as designed.
		if harnessChanged {
			body["harness"] = harnessFlag
		}
		if isolationChanged {
			body["isolation"] = isolationFlag
		}
		// Only forward "repo" when explicitly set. See the doc comment above
		// proxySpawn for why an unresolvable forwarded value must error rather
		// than fall back to the sidecar's own repo.
		if repoChanged {
			body["repo"] = repoFlag
		}
		if len(modelOverrideFlag) > 0 {
			modelsByRole, parseErr := parseModelOverrides(modelOverrideFlag)
			if parseErr != nil {
				return parseErr
			}
			if len(modelsByRole) > 0 {
				if encoded, encErr := json.Marshal(modelsByRole); encErr == nil {
					body["model_variant_overrides"] = string(encoded)
				}
			}
		}
		if err := proxyToHostAPI(apiURL, "/spawn", body, &resp); err != nil {
			return err
		}
		printProxiedSpawnBudget(cmd.ErrOrStderr(), resp.SpawnBudget)
		for _, sn := range resp.SessionNames {
			fmt.Printf("session %q created\n", sn)
		}
		if resp.Warning != "" {
			fmt.Fprintln(os.Stderr, resp.Warning)
		}
		// --wait on the abtest path is not supported — there are two
		// sessions and no single terminal definition. Surface this rather
		// than silently dropping the flag.
		if waitFlag, _ := cmd.Flags().GetBool("wait"); waitFlag {
			fmt.Fprintln(os.Stderr, "prism spawn --wait: not supported with --abtest (two sessions, no single terminal); skipping wait")
		}
		return nil
	}

	var resp struct {
		SessionName string `json:"session_name"`
		// Warning carries the sidecar's prism-binary staleness diagnostic,
		// set only when the sidecar that handled this spawn launched from a
		// binary a switch has since replaced. Empty in the common case —
		// the field is simply absent from the JSON then.
		Warning     string `json:"warning"`
		SpawnBudget string `json:"spawn_budget"`
	}
	body := map[string]any{
		"prompt":                 promptFlag,
		"agent":                  agentFlag,
		"profile":                profileFlag,
		"model":                  modelFlag,
		"variant":                variantFlag,
		"ignore_concurrency_cap": ignoreConcurrencyCapFlag,
		"over_budget":            overBudgetReason,
		"reuse":                  reuseFlag,
	}
	// Only forward "provider" when the user actually passed a value. An empty
	// string must never reach the host-side spawn as an explicit override —
	// the slot provider has to stay in effect.
	if providerFlag != "" {
		body["provider"] = providerFlag
	}
	// Forward --pr as "pr" (preserving PR identity end-to-end) rather than
	// resolving it to a branch client-side. Otherwise forward the (possibly
	// empty, meaning "host picks a timestamped default") branch.
	if prFlag != "" {
		body["pr"] = prFlag
	} else {
		body["branch"] = branchFlag
	}
	// Forward the keybind discriminator so the host-side /spawn handler
	// permits an empty prompt on this request. The handler still rejects
	// empty prompts from arbitrary HTTP callers that omit this field.
	if fromKeybind {
		body["from_keybind"] = true
	}
	if len(modelOverrideFlag) > 0 {
		modelsByRole, parseErr := parseModelOverrides(modelOverrideFlag)
		if parseErr != nil {
			return parseErr
		}
		if len(modelsByRole) > 0 {
			if encoded, err := json.Marshal(modelsByRole); err == nil {
				body["model_variant_overrides"] = string(encoded)
			}
		}
	}
	// Only forward "harness" when explicitly set. When absent, the host-side
	// spawn derives the harness from the profile slot as designed.
	if harnessChanged {
		body["harness"] = harnessFlag
	}
	// Only forward "isolation" when explicitly set. An empty value tells the
	// host-side spawn to fall back to config.json, which is correct only when
	// the user really did not pass the flag — so we must distinguish the
	// "absent" and "empty" cases here.
	if isolationChanged {
		body["isolation"] = isolationFlag
	}
	// Only forward "repo" when explicitly set. See the doc comment above
	// proxySpawn for why an unresolvable forwarded value must error rather
	// than fall back to the sidecar's own repo.
	if repoChanged {
		body["repo"] = repoFlag
	}
	if err := proxyToHostAPI(apiURL, "/spawn", body, &resp); err != nil {
		return err
	}
	printProxiedSpawnBudget(cmd.ErrOrStderr(), resp.SpawnBudget)
	// --wait: route through waitForSpawnTerminal using the sandbox-aware
	// probe. Without this the proxy path silently drops --wait and returns
	// immediately even though the caller asked for synchronous behaviour.
	waitFlag, _ := cmd.Flags().GetBool("wait")
	if waitFlag {
		jsonFlag, _ := cmd.Flags().GetBool("json")
		waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
		if !jsonFlag {
			fmt.Printf("session %q spawned; waiting for terminal state...\n", resp.SessionName)
			if resp.Warning != "" {
				fmt.Fprintln(os.Stderr, resp.Warning)
			}
		}
		return waitForSpawnTerminal(resp.SessionName, jsonFlag, waitTimeout)
	}
	fmt.Printf("session %q created\n", resp.SessionName)
	if resp.Warning != "" {
		fmt.Fprintln(os.Stderr, resp.Warning)
	}
	return nil
}

// validateProviderFlag enforces the two restrictions on `prism spawn
// --provider <name>`. Both the direct (host-shell) path and the
// proxy path call it before any session state is created, so a rejected
// combination leaves no worktree, no tmux session, and no DB row behind.
//
//  1. A non-pi --harness is rejected, and the error names both flags. This is
//     a deliberate deviation from --model / --variant, which are silently
//     scoped to pi: provider decides routing and billing, so silently
//     ignoring it produces a confidently wrong user.
//  2. --abtest is rejected, matching the existing --profile rule. Each abtest
//     arm draws its provider from its own profile slot by design.
//
// An empty providerFlag always passes: the flag was not given, so the profile
// slot's provider stays in effect.
func validateProviderFlag(providerFlag, harnessFlag string, abtest bool) error {
	if providerFlag == "" {
		return nil
	}
	if abtest {
		return fmt.Errorf("--abtest and --provider are mutually exclusive")
	}
	if !container.IsPIHarness(harnessFlag) {
		return fmt.Errorf(
			"--provider %q requires the pi harness, but --harness %q was given: "+
				"drop --provider or use --harness pi",
			providerFlag, harnessFlag)
	}
	return nil
}

var spawnCmd = &cobra.Command{
	Use:   "spawn",
	Short: "Create a new worktree from the current (or named) repo and switch to it",
	RunE:  runSpawn,
}

func init() {
	spawnCmd.Flags().String("branch", "", "Branch name (default: timestamped)")
	spawnCmd.Flags().String("pr", "", "PR number — check out its branch")
	spawnCmd.Flags().String("repo", "", "Repo shorthand name or absolute path (default: inferred from current pane)")
	addPromptFlags(spawnCmd)
	spawnCmd.Flags().String("agent", "", `Agent to use (default: "coordinator" on main, "worker" otherwise)`)
	spawnCmd.Flags().Bool("attach", false, "Switch the current tmux client to the new session")
	spawnCmd.Flags().String("profile", "", "Model profile name from ~/.config/prism/profiles.json (e.g. anthropic, gemini-hybrid)")
	spawnCmd.Flags().StringArray("abtest", nil, "A/B test: spawn two sessions with the given profile names (e.g. --abtest profileA --abtest profileB); mutually exclusive with --profile")
	spawnCmd.Flags().String("model", "", "Model identifier override (e.g. anthropic/claude-sonnet-4-6); overrides profile's primary model")
	spawnCmd.Flags().String("variant", "", "Model variant override for all agents (e.g. high, max, minimal)")
	spawnCmd.Flags().String("provider", "", "Routing provider override for all agents (e.g. anthropic, openrouter); overrides the profile slot's provider. Pi harness only; mutually exclusive with --abtest. When --model also carries a provider prefix, make the two agree — pi only strips a matching prefix.")
	spawnCmd.Flags().StringArray("model-override", nil, "Per-role model override in role=model format (repeatable, e.g. review-context=google/gemini-2.5-pro)")
	spawnCmd.Flags().String("isolation", "", "Isolation mode: bwrap, sandbox-exec, or host (default: from ~/.config/prism/config.json)")
	spawnCmd.Flags().String("harness", "pi", "Agent harness to use; valid values are determined by registered harnesses")
	spawnCmd.Flags().Bool("ignore-concurrency-cap", false, config.IgnoreConcurrencyCapHelp)
	spawnCmd.Flags().String("over-budget", "", overBudgetHelp)
	spawnCmd.Flags().Bool("wait", false, "Block until the spawned agent finishes its initial prompt. Without --wait, returns immediately.")
	spawnCmd.Flags().Duration("wait-timeout", defaultSpawnWaitTimeout, "Timeout for --wait. Ignored when --wait is not set.")
	spawnCmd.Flags().Bool("json", false, "Emit the terminal status as a JSON object on stdout (only useful with --wait). Suppresses textual output.")
	spawnCmd.Flags().Bool("reuse", false, "If a healthy session already exists on the requested branch, return its details and exit 0 instead of failing")
	// --prompt-source is an internal flag used by the host-API /spawn handler
	// to override the auto-detected prompt source.
	// It is hidden from --help because end users should never pass it directly.
	spawnCmd.Flags().String("prompt-source", "", "")
	_ = spawnCmd.Flags().MarkHidden("prompt-source")
	rootCmd.AddCommand(spawnCmd)
}

// resolveIsolationMode returns the effective isolation mode for a spawn
// invocation, applying flag precedence and validation via registry.Resolve:
//
//  1. --isolation flag (explicit override), validated against known values
//  2. cfg.DefaultIsolationMode (from config.json; compiled-in default "host")
//
// Returns an error if --isolation has an unknown value, or if the resolved
// mode is "bwrap" on a non-Linux platform, or if the resolved mode is
// "sandbox-exec" on a non-Darwin platform.
//
// Platform availability is checked via the registered Isolator's Available()
// method, but only for non-container modes. The container availability checks
// live in the runSpawn caller (gated by isoCaps.IsContainer, always false in
// current code).
func resolveIsolationMode(cmd *cobra.Command, cfg config.Config) (config.IsolationMode, error) {
	isolationFlag, _ := cmd.Flags().GetString("isolation")
	return resolveIsolationFlag(isolationFlag, cmd.Flags().Changed("isolation"), cfg)
}

// resolveIsolationFlag is resolveIsolationMode for an --isolation value
// that the caller already read. prism switch and prism launch use it, so
// their errors for an unknown mode and for a platform mode are the errors
// of prism spawn.
func resolveIsolationFlag(isolationFlag string, changed bool, cfg config.Config) (config.IsolationMode, error) {
	mode, err := container.Resolve(container.ResolveInput{
		IsolationFlag:        isolationFlag,
		IsolationFlagChanged: changed,
		ConfigDefault:        cfg.DefaultIsolationMode,
	})
	if err != nil {
		return "", err
	}
	// Skip Available() for container modes (none in current code) — the
	// container availability check runs later in runSpawn so it
	// happens after the worktree-irrelevant pre-flight is complete.
	if container.CapabilitiesFor(mode).IsContainer {
		return mode, nil
	}
	iso, err := container.For(mode, container.ConstructorOpts{})
	if err != nil {
		return "", err
	}
	if err := iso.Available(); err != nil {
		return "", err
	}
	return mode, nil
}

// spawnSessionFn starts the session of `prism spawn`. Tests replace it to
// read the SpawnOpts without tmux or a sidecar.
var spawnSessionFn = session.SpawnSession

func runSpawn(cmd *cobra.Command, args []string) (retErr error) {
	// rootCmd sets SilenceUsage + SilenceErrors globally, so RunE errors do
	// not dump the usage block or double-print.
	if apiURL := os.Getenv("PRISM_HOST_API"); apiURL != "" {
		return proxySpawn(apiURL, cmd)
	}

	// --abtest is mutually exclusive with --profile. Check before any
	// side-effects so the error surfaces immediately.
	abtestProfiles, _ := cmd.Flags().GetStringArray("abtest")
	profileFlag, _ := cmd.Flags().GetString("profile")
	if len(abtestProfiles) > 0 && cmd.Flags().Changed("profile") {
		return fmt.Errorf("--abtest and --profile are mutually exclusive")
	}
	// --provider validation. Both checks run here, before any
	// side effect, so a rejected combination creates no worktree, no tmux
	// session, and no DB row. The harness check deliberately precedes the
	// harness-registry lookup further down so the error names BOTH flags
	// rather than reporting an unknown harness.
	providerFlag, _ := cmd.Flags().GetString("provider")
	providerHarnessFlag, _ := cmd.Flags().GetString("harness")
	if err := validateProviderFlag(providerFlag, providerHarnessFlag, len(abtestProfiles) > 0); err != nil {
		return err
	}
	// Route to the abtest path when --abtest is provided with exactly two profiles.
	if len(abtestProfiles) > 0 {
		if len(abtestProfiles) != 2 {
			return fmt.Errorf("--abtest requires exactly two profile names (got %d)", len(abtestProfiles))
		}
		return runAbtestSpawn(cmd, abtestProfiles[0], abtestProfiles[1])
	}
	_ = profileFlag // used below

	branchFlag, _ := cmd.Flags().GetString("branch")
	prFlag, _ := cmd.Flags().GetString("pr")
	repoFlag, _ := cmd.Flags().GetString("repo")
	agentFlag, _ := cmd.Flags().GetString("agent")
	// profileFlag was already read above for the abtest mutual-exclusion check.
	// providerFlag was already read above for the --provider validation.
	modelFlag, _ := cmd.Flags().GetString("model")
	variantFlag, _ := cmd.Flags().GetString("variant")
	harnessFlag, _ := cmd.Flags().GetString("harness")
	modelOverrideRaw, _ := cmd.Flags().GetStringArray("model-override")
	modelsByRole, err := parseModelOverrides(modelOverrideRaw)
	if err != nil {
		return err
	}

	// Validate harness BEFORE any session state is created (no worktree, no
	// tmux session, no DB row).
	// Note: harness resolution from profile slot happens later (after the profile
	// and planned role are resolved), so validation runs a second time there too.
	if _, ok := harness.Lookup(harnessFlag); !ok {
		return fmt.Errorf("unknown harness %q: valid harnesses: %s", harnessFlag, strings.Join(harness.Names(), ", "))
	}

	promptText, promptSource, err := resolvePromptWithSource(cmd)
	if err != nil {
		return err
	}
	// --prompt-source is a hidden internal flag set by the host-API /spawn
	// handler so that proxy-spawned sessions carry "proxy-spawn" instead of
	// the auto-detected "cli-positional".
	if overrideSource, _ := cmd.Flags().GetString("prompt-source"); overrideSource != "" {
		promptSource = overrideSource
	}
	// `prism spawn --pr <number>` always targets a pre-existing PR (Case 1 in
	// agents/coordinator.md), so it never authored the PR. This is the single
	// host-side injection point for the read-only guidance: the
	// host-API /spawn handler always shells out to `prism spawn --pr <n>` for
	// a sandboxed caller, whether the caller ran `prism pr <number>` or
	// `prism spawn --pr <number>` — both funnel through here. A direct
	// (non-proxied) `prism spawn --pr <number>` on the host hits this same
	// line. withPRReadOnlyGuidance is idempotent, so a prompt that already
	// carries the guidance (forwarded from cmd/pr.go's own client-side
	// injection) is not wrapped twice.
	if prFlag != "" {
		promptText = withPRReadOnlyGuidance(promptText)
	}
	attachFlag, _ := cmd.Flags().GetBool("attach")
	// headless when invoked from a shell/agent rather than the tmux keybinding.
	// The keybinding sets PRISM_KEYBIND_SPAWN=1; --attach overrides to force a switch.
	fromKeybind := os.Getenv("PRISM_KEYBIND_SPAWN") != ""
	// Reject an empty prompt at the operator boundary. When the hidden
	// --prompt-source flag is set we are running as the child of the host-API
	// /spawn handler, which has already validated that req.Prompt is non-empty.
	// Skipping the check there keeps the proxy's own 400 surface as the source
	// of truth for that path.
	//
	// Keybind carve-out: the tmux Prefix+a keybind invokes `prism spawn
	// --attach` with no --prompt because the operator types the initial prompt
	// to the live agent after the popup attaches. The keybind sets
	// PRISM_KEYBIND_SPAWN=1 (the `fromKeybind` discriminator — a dedicated
	// sentinel that no sandbox injects), so an empty prompt on that path is
	// legitimate and must be allowed through.
	if promptText == "" && promptSource != "proxy-spawn" && !fromKeybind {
		return emptyPromptError(cmd, "prism spawn")
	}
	cfg := config.Load()

	// Resolve the effective isolation mode. This validates --isolation
	// and falls back to config.json.
	// Done BEFORE any side effects (no worktree, no tmux session, no DB row).
	//
	// Note: project_isolation_overrides is intentionally NOT consulted here.
	// prism spawn creates a new worktree in a git repo and should respect the
	// explicit --isolation flag and machine default only. The per-path override
	// is applied by prism switch (opening an existing path) and prism restore
	// (re-creating a session for a stored path).
	isolationMode, err := resolveIsolationMode(cmd, cfg)
	if err != nil {
		return err
	}

	// Look up the isolation capabilities for this mode. All per-mode branching
	// below reads from isoCaps rather than comparing against raw mode constants.
	isoCaps := container.CapabilitiesFor(isolationMode)

	// Container availability check: when container mode is active (never, in
	// current code) verify the runtime is available before touching anything.
	// resolveIsolationMode has already validated platform availability for
	// bwrap / sandbox-exec via iso.Available(). This branch fires only when
	// isoCaps.IsContainer.
	if isoCaps.IsContainer {
		iso, isoErr := container.For(isolationMode, container.ConstructorOpts{})
		if isoErr != nil {
			return isoErr
		}
		if err := iso.Available(); err != nil {
			return err
		}
	}

	// Concurrency cap checks: BEFORE any session-creation side effects
	// (no worktree, no tmux session, no DB row on refusal).
	// The bwrap cap guards against process-count exhaustion from uncapped
	// bwrap sessions (each is a host process with no per-session memory ceil).
	// The sandbox-exec cap mirrors the bwrap cap for Darwin sessions.
	if err := checkConcurrencyCap(cmd, "spawn", isolationMode); err != nil {
		return err
	}

	// Load the profiles file. It carries the per-role slots (model, provider,
	// thinking) and agent_env_vars for host-mode injection. Always attempt to
	// load; treat a missing file as fatal only when a sandboxed mode or
	// --profile is active (those paths strictly require the file). For
	// host-mode sessions without a profile flag, a missing file is non-fatal —
	// agent env vars simply won't be injected.
	var pf *config.ProfilesFile
	{
		var loadErr error
		pf, loadErr = config.LoadProfiles()
		if loadErr != nil {
			if isoCaps.RequiresProfilesFile || profileFlag != "" {
				return loadErr
			}
			proglog.Warnf("[prism spawn] warning: could not load profiles.json (agent env vars will not be injected): %v\n", loadErr)
			pf = nil
		}
	}
	// Resolve the active profile applying the runtime-state file precedence:
	//
	//   1. Explicit --profile flag (highest)
	//   2. Runtime state file at $XDG_STATE_HOME/prism/active-profile
	//   3. pf.Default (the nix-configured default, lowest)
	//
	// Errors from the state-file read path are surfaced — corrupt state is
	// a real problem, not a fallthrough condition.
	resolvedProfile, profileSource, err := config.ResolveActiveProfile(pf, profileFlag)
	if err != nil {
		return err
	}
	_ = profileSource // intentionally unused

	// Resolve the bare repo root from the current pane path (or --repo flag).
	bareRoot, err := resolveBareRoot(repoFlag)
	if err != nil {
		return err
	}

	// Resolve the branch name.
	branch, err := resolveBranch(bareRoot, branchFlag, prFlag)
	if err != nil {
		return err
	}

	// Pre-flight dedupe check: refuse (or reuse) when an active session already
	// exists for this repo+branch. This prevents git/tmux/DB conflicts from
	// a half-failed retry and gives the caller a structured error pointing at
	// recovery options. The check is a single DB query — no worktree, no tmux
	// session, no DB row is created before this point.
	//
	// mainCoordinatorReuse: `prism spawn --branch main` defaults to
	// reuse semantics. The bare+worktree layout means the main worktree
	// already exists at `<bareRoot>/main/`, and there is at most one
	// coordinator per repo (invariant relied on by `prism escalate`
	// discovery and the merge queue), so treating a repeat spawn as
	// "ensure coordinator, then tell it" is unambiguous. The special-case
	// uses the same literal `branch == "main"` check spawn already uses for
	// coordinator role inference. Explicit --reuse alongside --branch main
	// is a harmless no-op.
	reuseFlag, _ := cmd.Flags().GetBool("reuse")
	mainCoordinatorReuse := branch == "main"
	reuseEffective := reuseFlag || mainCoordinatorReuse
	{
		d, dbErr := openDB()
		if dbErr == nil {
			defer d.Close()
			repoName := strings.TrimSuffix(filepath.Base(bareRoot), ".git")
			// Dedupe against the full worktree path — the value production
			// writers store in `agent_status.worktree` (SpawnOpts.Worktree =
			// worktreePath at cmd/spawn.go's SpawnSession call site, and
			// `event tmux-session-start --worktree <dir>` from every pane).
			// The branch name alone never matches a real DB row, so the reuse
			// dedupe must use the full path.
			existing, lookupErr := d.ActiveStatusForRepoWorktree(repoName, filepath.Join(bareRoot, branch))
			// ActiveStatusForRepoWorktree filters by ended_at IS NULL, so a
			// session whose row was just `prism cleanup`’d (ended_at
			// stamped) is invisible here — a re-spawn on the same branch
			// proceeds and the state-machine table allows the row to be
			// re-seeded from any non-deleted terminal state (error /
			// finished / interrupted) back to idle. That is why both
			// recovery messages below truthfully point at `prism cleanup`.
			if lookupErr == nil && existing != nil {
				// Self-delivery guard: refuse when the resolved target session
				// is the calling session itself. This is the reuse-path safety
				// net for the failure mode where a dropped/mis-resolved --repo
				// (or an ordinary --branch main) causes the target to resolve
				// back to the caller — the caller would otherwise be told the
				// spawn succeeded while its own prompt is delivered to itself.
				// PRISM_SESSION_NAME identifies the caller: on the proxy path
				// the host-API /spawn handler sets it to the requesting
				// sidecar's own session (see host_api.go); on a direct
				// host-shell invocation it is set only when the caller is
				// itself running inside a named prism session, so this guard
				// holds with or without --repo. Fires before any prompt
				// delivery or success output below.
				if invoker := os.Getenv("PRISM_SESSION_NAME"); invoker != "" && invoker == existing.SessionName {
					return selfDeliveryError(existing.SessionName, invoker)
				}
				// There is an active session for this branch.
				// Healthy = state not "error" and not "deleted".
				broken := existing.State == "error" || existing.State == "deleted"
				if reuseEffective {
					if broken {
						return fmt.Errorf(
							"prism spawn --reuse: existing session %q is in a broken state (%s)\n"+
								"run: prism cleanup --yes --session %s",
							existing.SessionName, existing.State, existing.SessionName)
					}
					// --branch main reuse with --prompt: deliver the prompt to
					// the running coordinator so `prism spawn --repo <x>
					// --branch main --prompt '...'` is a one-shot "ensure
					// coordinator, then tell it". The waiting-state guard
					// mirrors `prism prompt`: a paused coordinator is expecting
					// direct human input, so a programmatic prompt corrupts the
					// input field.
					//
					// The guard is scoped to mainCoordinatorReuse so the
					// `--reuse` (feature-branch) path stays a pure
					// details-print no-op.
					if mainCoordinatorReuse && promptText != "" {
						if existing.State == "waiting" {
							return waitingStateError(existing.SessionName)
						}
						if deliverErr := promptdelivery.DeliverToSession(existing.SessionName, existing, promptText, "", "steer"); deliverErr != nil {
							return fmt.Errorf("deliver prompt to %s: %w", existing.SessionName, deliverErr)
						}
					}
					// Healthy session — emit its details and exit 0.
					agentName := ""
					if existing.AgentName != nil {
						agentName = *existing.AgentName
					}
					port := 0
					if existing.HarnessPort != nil {
						port = *existing.HarnessPort
					}
					fmt.Fprintf(cmd.OutOrStdout(), "reuse: existing session %q (agent: %s, port: %d)\n",
						existing.SessionName, agentName, port)
					return nil
				}
				// No --reuse: refuse with a structured error.
				return fmt.Errorf(
					"prism spawn: branch %q already has an active session %q\n"+
						"to clean it up: prism cleanup --yes --session %s\n"+
						"to reuse it: prism spawn --branch %s --reuse",
					branch, existing.SessionName, existing.SessionName, branch)
			}
		}
	}

	// Validate the active profile defines a slot for the session's role
	// before spending I/O on worktree creation. The active profile here is
	// whatever ResolveActiveProfile returned above — flag → state file → nix
	// default — so a stale runtime state file pointing at an invalid profile
	// is rejected here with the same shape of error as a bad --profile flag.
	//
	// The session role is the explicit --agent flag when set, otherwise
	// inferred from the branch name (main → coordinator, anything else →
	// worker, mirroring session.DefaultAgent).
	//
	// Keyed on resolvedProfile alone, NOT on `pf != nil && resolvedProfile
	// != ""`. A nil pf paired with a non-empty profile name is reachable:
	// profiles.json fails to load (non-fatal in host mode with no --profile),
	// while the active-profile state file still names a profile, which
	// ResolveActiveProfile returns unchanged. Letting RequireSlot's nil-pf
	// branch fire rejects that state and keeps `prism spawn` and `prism pr`
	// (cmd/pr.go) deciding the same misconfiguration the same way.
	//
	// The gate does not check --model / --variant / --provider: a state file
	// naming a profile that cannot be read is broken whether or not an
	// override accompanies it.
	plannedRole := plannedSpawnRole(agentFlag, branch)
	if resolvedProfile != "" {
		if err := config.RequireSlot(pf, resolvedProfile, plannedRole); err != nil {
			// When the failure stems from the state file (not the flag),
			// add a hint pointing at `prism profile use` so users have a
			// clear recovery path.
			if profileFlag == "" && profileSource == "state-file" {
				return fmt.Errorf("%w\nhint: the active profile is set via the runtime state file ($XDG_STATE_HOME/prism/active-profile). Run `prism profile use <name>` to switch to a valid profile",
					err)
			}
			return err
		}

		// Pi is the sole harness. Use it directly unless --harness was
		// explicitly set by the caller.
		if !cmd.Flags().Changed("harness") {
			harnessFlag = "pi"
		}
	}

	// The spawn budget line. It runs after every early return that starts no
	// session (dedupe refusal, reuse) and before the first side effect.
	if err := enforceWorkerSpawnBudget(cmd, plannedRole, cfg, bareRoot, branch); err != nil {
		return err
	}

	// Create the worktree (handles local, remote-tracking, and new branches).
	//
	// mainCoordinatorReuse path: `prism spawn --branch main` on a repo whose
	// main worktree already exists at `<bareRoot>/main/` (the bare+worktree
	// default) skips `git.CreateWorktree` — which fails with a git "already
	// checked out" error on an existing worktree — and starts the coordinator
	// on the existing worktree. When no main worktree is registered (e.g. repo
	// default branch is not "main" or the repo has not been converted), fall
	// through to CreateWorktree.
	var worktreePath string
	// createdWorktree is non-nil only when THIS spawn created the worktree
	// — never on the mainCoordinatorReuse fast path, which reuses the
	// existing main worktree. It arms the deferred caller-level rollback
	// below and is disarmed once SpawnSession succeeds.
	var createdWorktree *git.CreatedWorktree
	if mainCoordinatorReuse {
		if wt, ok := existingWorktreeForBranch(bareRoot, branch); ok {
			worktreePath = wt
		}
	}
	if worktreePath == "" {
		created, wtErr := git.CreateWorktree(bareRoot, branch)
		if wtErr != nil {
			return fmt.Errorf("create worktree: %w", wtErr)
		}
		worktreePath = created.Path
		createdWorktree = &created
	}
	// Caller-level rollback: a failure in any step between worktree
	// creation and SpawnSession success removes the freshly created worktree
	// (and deletes the branch only when it was freshly forked by this spawn
	// and still has no commits beyond its fork point). Rollback failures are
	// logged, never returned — the original error must not be masked.
	defer func() {
		if retErr != nil {
			rollbackCreatedWorktree(bareRoot, createdWorktree, "prism spawn")
		}
	}()

	// Build SpawnOpts and call session.SpawnSession — the single shared
	// primitive for creating a prism session end-to-end (port allocation,
	// DB seed with root_agent_name, tmux session creation, sidecar startup).
	sessionName, err := session.NameFor(worktreePath, bareRoot)
	if err != nil {
		return err
	}
	// DefaultAgent (not DefaultAgentForSession) is intentional here: at spawn
	// time the session does not yet have a DB row, so there is no root_agent_name
	// to read back. This call ASSIGNS the agent type for the new session (written
	// to DB via SpawnOpts.AgentRole → UpsertStatusSeedRootAgentName). Reads of an
	// existing session's type use DefaultAgentForSession (e.g. in restore.go).
	agentRole := session.DefaultAgent(worktreePath, agentFlag)
	headless := !fromKeybind && !attachFlag

	// Resolve harness-specific env var names and runtime env vars.
	// These are populated from the harness adapter and threaded through
	// SpawnOpts → Opts → buildDirectOpencodeCmd so that no
	// harness-specific string literals appear in the session package.
	// harnessFlag was already validated above, so the error is unreachable.
	h, _ := harness.New(harnessFlag, "", nil, "", "")
	// Keybind carve-out: when the spawn was initiated by the tmux Prefix+a
	// keybind and no prompt was supplied, opt out of the empty-prompt guard
	// in SpawnSession. The operator types the initial prompt to the live agent
	// after the popup attaches. Any other combination (non-keybind, or keybind
	// with an explicit --prompt) keeps the guard active.
	allowEmptyPrompt := fromKeybind && promptText == ""

	// Compute the skills manifest hash and the agent role file hash before
	// building SpawnOpts so they land on the spawn_inputs row written by
	// SpawnSession. Errors are non-fatal: a missing or unreadable input
	// produces an empty hash (which SpawnSession then writes as NULL).
	skillsDir := prismSkillsDir()
	skillsManifestHash, skillsHashErr := skills.ComputeManifest(skillsDir)
	if skillsHashErr != nil {
		proglog.Warnf("[prism spawn] warning: could not compute skills manifest hash: %v\n", skillsHashErr)
		skillsManifestHash = ""
	}
	agentRoleFilePath := prismAgentRolePath(agentRole)
	agentPromptHash, agentHashErr := skills.ComputeAgentPromptHash(agentRoleFilePath)
	if agentHashErr != nil {
		proglog.Warnf("[prism spawn] warning: could not compute agent prompt hash: %v\n", agentHashErr)
		agentPromptHash = ""
	}

	// spawn_inputs audit fields: collected here, written by SpawnSession via
	// SpawnOpts. Raw user-passed flag values — isolationMode above is the
	// *resolved* value; this is the raw --isolation flag.
	isolationFlagRaw, _ := cmd.Flags().GetString("isolation")
	prNumber := 0
	if prFlag != "" {
		if n, convErr := strconv.Atoi(prFlag); convErr == nil {
			prNumber = n
		}
	}

	spawnOpts := session.SpawnOpts{
		SessionName:  sessionName,
		Repo:         repoFromWorktreePath(worktreePath),
		Worktree:     worktreePath,
		AgentRole:    agentRole,
		Prompt:       promptText,
		PromptSource: promptSource,
		// InvokerSession populates the from_session field of the durable
		// session.spawn_intent / session.spawn_failed events written by
		// SpawnSession. Sourced from PRISM_SESSION_NAME so both
		// tmux-attached spawns (coordinator running `prism spawn`) and
		// host-API-shelled spawns (sidecar sets PRISM_SESSION_NAME to the
		// invoker) carry it. Bare CLI spawns run outside a session and
		// leave this empty — SpawnSession then writes the durable rows
		// without an invoker field and skips the bus_messages notification.
		InvokerSession:   os.Getenv("PRISM_SESSION_NAME"),
		Layout:           session.LayoutFull,
		IsolationMode:    string(isolationMode),
		PluginHostPath:   cfg.SidecarPluginPath,
		RuntimeEnvVars:   h.RuntimeEnv(),
		HarnessName:      harnessFlag,
		ModelsByRole:     modelsByRole,
		AllowEmptyPrompt: allowEmptyPrompt,
		// CLI overrides flow through to the tmux pane command
		// so `prism agent-run` (bwrap / sandbox-exec) and direct pi (host)
		// receive --model / --variant on the final argv.
		Model:   modelFlag,
		Variant: variantFlag,
		// Provider override. Validated above as pi-only, so every downstream
		// emit site sees a pi harness when it is non-empty.
		Provider: providerFlag,
		// ── spawn_inputs audit fields ─────────────────────────
		ProfileName:          resolvedProfile,
		ModelFlag:            modelFlag,
		VariantFlag:          variantFlag,
		ProviderFlag:         providerFlag,
		AgentFlag:            agentFlag,
		HarnessFlag:          harnessFlag,
		IsolationFlag:        isolationFlagRaw,
		PRNumber:             prNumber,
		BranchFlag:           branchFlag,
		IgnoreConcurrencyCap: ignoreConcurrencyCapFlagFromCmd(cmd),
		SkillsManifestHash:   skillsManifestHash,
		AgentPromptHash:      agentPromptHash,
		// ────────────────────────────────────────────────────────
		// PRRef takes the raw --pr value, not prNumber: gh also resolves a
		// URL or a branch, and prNumber is 0 for those.
		PRRef: prFlag,
		// PIExtensionDir is the host-side prism PI extension directory
		// (populated by Nix into config.json). Forwarded so that host-mode
		// pi launches pass --extension <dir>/prism.ts.
		PIExtensionDir: cfg.PIExtensionDir,
		// ForceFresh=true: spawn always wants a new instance. If a session
		// with the same name already exists it is a stale zombie and should
		// be killed.
		ForceFresh: true,
		Headless:   headless,
		// An investigator gets a read-only worktree under bwrap and
		// sandbox-exec. Under host, nothing enforces it. Under bwrap, the git
		// dir and the bare repo stay writable. Under sandbox-exec, only the
		// shared git paths and FETCH_HEAD in the git dir do, and the branch ref
		// does not (docs/invariants/sandbox-git-write-scope.md). See
		// SpawnOpts.WorktreeReadOnly.
		WorktreeReadOnly: agentRole == "investigate",
		// ReadinessTimeout=DefaultReadinessTimeout (30s) gates SpawnSession's
		// return on the agent actually binding its port.
		// Single-worker spawns benefit from the same readiness check that
		// review fan-outs do: an operator running `prism spawn --branch foo`
		// sees a clear "failed to start: not ready within 30s" instead of
		// "session created" followed by a session that idles forever
		// because the agent never came up.
		ReadinessTimeout: session.DefaultReadinessTimeout,
	}
	// For socket-pipe harnesses (e.g. "pi") in host isolation mode, pre-compute
	// the Unix socket path so agentPaneEnvVars can inject PRISM_HARNESS_PIPE
	// into the tmux pane. bwrap and sandbox-exec set PRISM_HARNESS_PIPE via
	// their own paths (bwrap.go --setenv); only inject here for host mode.
	if hShape, hShapeOK := harness.ShapeOf(harnessFlag); hShapeOK && hShape == harness.TransportSocketPipe && string(isolationMode) == "host" {
		if pipePath, pipeErr := session.SidecarHarnessPipePath(sessionName); pipeErr == nil {
			spawnOpts.HarnessPipeSockPath = pipePath
		} else {
			proglog.Warnf("[prism spawn] warning: could not resolve harness pipe path for %q: %v\n", sessionName, pipeErr)
		}
	}
	// AgentEnvVars only applies to host-mode sessions. Sandboxed sessions
	// receive env vars via their own injection paths. The map is filtered by
	// role before the SpawnOpts are constructed — the same filter the
	// sandboxed dispatch paths apply in cmd/agent_run.go.
	if pf != nil && !isoCaps.IsContainer {
		spawnOpts.AgentEnvVars = config.FilterAgentEnvVarsForRole(agentRole, pf.AgentEnvVars)
	}

	d, dbErr := openDB()
	if dbErr != nil {
		return fmt.Errorf("spawn: open db: %w", dbErr)
	}
	defer d.Close()

	// SpawnSession is the canonical spawn_inputs writer: it builds
	// the row from SpawnOpts fields populated above and inserts it after the
	// sessions row exists. No post-spawn writer is needed here.
	if err := spawnSessionFn(d, spawnOpts); err != nil {
		return err
	}
	// The session is live: disarm the worktree rollback. Later failures
	// (--wait terminal-state polling, tmux attach) happen against a
	// successfully spawned session and must not tear down its worktree.
	createdWorktree = nil

	waitFlag, _ := cmd.Flags().GetBool("wait")
	jsonFlag, _ := cmd.Flags().GetBool("json")
	waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
	if waitFlag {
		// In --wait + --json mode, suppress the "session %q created" line
		// so stdout is JSON-only at the end of the wait.
		if !jsonFlag {
			fmt.Printf("session %q spawned; waiting for terminal state...\n", sessionName)
		}
		return waitForSpawnTerminal(sessionName, jsonFlag, waitTimeout)
	}

	if headless {
		fmt.Printf("session %q created\n", sessionName)
		return nil
	}
	return session.Attach(sessionName)
}

// existingWorktreeForBranch returns the path of a worktree that is already
// registered for branch under bareRoot, or ("", false) when no such worktree
// exists. Used by the `prism spawn --branch main` reuse path so a
// headless coordinator can start on the existing main worktree instead of
// failing at `git.CreateWorktree`.
//
// The match is on the exact path `<bareRoot>/<branch>/` — the layout every
// prism bare+worktree repo uses. A worktree registered elsewhere (e.g. via
// `git worktree add /tmp/other main`) is intentionally NOT matched because
// the session naming derives the branch component from the worktree's own
// git symbolic-ref via `session.NameFor`, and we want the resulting session
// name to be `<repo>@main` — the coordinator name the escalate discovery
// and merge queue expect.
//
// The comparison uses filepath.EvalSymlinks on both sides so that a bareRoot
// under a symlinked prefix (e.g. `/tmp/...` → `/private/tmp/...` on macOS)
// still matches the paths git records in `worktree list --porcelain`.
// EvalSymlinks failure (e.g. a missing path) falls back to the raw string
// so the function remains safe when the on-disk state is partially set up.
func existingWorktreeForBranch(bareRoot, branch string) (string, bool) {
	expected := filepath.Join(bareRoot, branch)
	expectedResolved := resolveSymlinksOrRaw(expected)
	for _, w := range git.Worktrees(bareRoot) {
		if w == expected || resolveSymlinksOrRaw(w) == expectedResolved {
			return expected, true
		}
	}
	return "", false
}

// resolveSymlinksOrRaw returns filepath.EvalSymlinks(p) or p on error.
func resolveSymlinksOrRaw(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}

// prismSkillsDir returns the path to the prism skills directory,
// respecting XDG_CONFIG_HOME with a ~/.config fallback.
func prismSkillsDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "prism", "skills")
}

// prismAgentRolePath returns the path to the prism agent role file for
// the given role name, respecting XDG_CONFIG_HOME with a ~/.config fallback.
func prismAgentRolePath(role string) string {
	if role == "" {
		return ""
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "prism", "agents", role+".md")
}

// ignoreConcurrencyCapFlagFromCmd reads --ignore-concurrency-cap if present.
// Safe to call on commands that do not register the flag (returns false).
// Used to populate SpawnOpts.IgnoreConcurrencyCap for the spawn_inputs audit
// row written by SpawnSession.
func ignoreConcurrencyCapFlagFromCmd(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	v, _ := cmd.Flags().GetBool("ignore-concurrency-cap")
	return v
}

// resolveBareRoot returns the bare repo root to operate on.
// If repoFlag is set, it is resolved as a shorthand name under ~/code or as a
// full path. If not set, the current pane path is used.
func resolveBareRoot(repoFlag string) (string, error) {
	if repoFlag != "" {
		return resolveRepo(repoFlag)
	}

	// Fall back to inferring from the current tmux pane path.
	// PRISM_BARE_ROOT is injected by the sidecar into container environments
	// where the bare repo is mounted at a fixed path (/prism-git) that is not
	// a parent of the worktree (/workspace). The parent-walk heuristic below
	// cannot find it, so honour this override directly. Accepts both the prism
	// project root (containing .bare/) and a raw bare git dir (e.g. /prism-git
	// itself in container mode).
	if bareRootEnv := os.Getenv("PRISM_BARE_ROOT"); bareRootEnv != "" {
		if git.IsBareRepo(bareRootEnv) || git.IsRawBareGitDir(bareRootEnv) {
			return bareRootEnv, nil
		}
		return "", fmt.Errorf("PRISM_BARE_ROOT=%q is not a prism bare repo", bareRootEnv)
	}

	panePathRaw := os.Getenv("PRISM_SPAWN_PATH")
	if panePathRaw == "" {
		var err error
		panePathRaw, err = tmux.CurrentPanePath()
		if err != nil || panePathRaw == "" {
			return "", fmt.Errorf("could not determine current pane path")
		}
	}

	// The pane path can be in the worktree of a session, which the session
	// can write. OuterBareRoot ignores a .bare that the session makes there.
	// prism spawn runs `git worktree add` in this root on the host.
	bareRoot := git.OuterBareRoot(panePathRaw)
	if bareRoot == "" {
		if git.IsInsideRegularRepo(panePathRaw) {
			return "", fmt.Errorf("this repo isn't using the worktree layout yet\nuse C-f to convert it first")
		}
		return "", fmt.Errorf("not inside a git repo")
	}
	return bareRoot, nil
}

// selfDeliveryError builds the error returned when a spawn resolves to the
// calling session itself (the reuse-path safety net — see the call site in
// runSpawn). The wording is load-bearing: a caller told only "delivery
// failed" tends to reconstruct the prompt from memory, and a reconstruction
// is lossy (issue #2982's field evidence: a four-item request lost one item
// on reconstruction). Naming the recovery action — re-send the original
// text, don't rewrite it — is the fix for that half of the failure.
func selfDeliveryError(targetSession, invoker string) error {
	return fmt.Errorf(
		"prism spawn: refusing to deliver to %q — that is the calling session (%q); no prompt was delivered\n"+
			"once the intended target is reachable, re-send the original prompt text — do not rewrite it from memory",
		targetSession, invoker)
}

// resolveRepo resolves a repo shorthand (e.g. "nixos-config") to a full path
// under ~/code, or accepts an absolute path directly.
//
// A project root inside another project is refused: it is in a worktree,
// which a sandboxed session can write. prism spawn runs `git worktree add`
// in the root on the host. See docs/invariants/host-git-commands.md.
func resolveRepo(nameOrPath string) (string, error) {
	// Absolute or home-relative path — use as-is.
	candidate := expandHome(nameOrPath)
	if filepath.IsAbs(candidate) {
		if git.IsBareRepo(candidate) {
			return refuseNestedRepo(candidate)
		}
		return "", fmt.Errorf("not a prism bare repo: %s", candidate)
	}

	// Shorthand: look under the configured project locations.
	for _, loc := range switchProjectLocations() {
		p := filepath.Join(expandHome(loc), nameOrPath)
		if git.IsBareRepo(p) {
			return refuseNestedRepo(p)
		}
	}

	return "", fmt.Errorf(
		"repo %q not found under ~/code — no session was created, so nothing was delivered anywhere\nhint: run `prism clone <url>` to add it",
		nameOrPath,
	)
}

// refuseNestedRepo returns root, or an error when root is inside another
// prism project.
func refuseNestedRepo(root string) (string, error) {
	if outer := git.OuterBareRoot(root); outer != filepath.Clean(root) {
		return "", fmt.Errorf("%s is inside the prism project %s, so it is not a project root", root, outer)
	}
	return root, nil
}

// resolveBranch determines the branch name to use for the new worktree.
// Priority: --pr flag > --branch flag > timestamped default.
//
// A branch outside sessionname.BranchSafeSet is refused before any worktree
// exists. The session name holds the branch, and tmux.nix puts the session
// name into shell commands. A PR head branch is the main risk: the author of
// the PR picks it, and git accepts shell syntax in a branch name.
func resolveBranch(bareRoot, branchFlag, prFlag string) (string, error) {
	branch, err := resolveBranchSource(bareRoot, branchFlag, prFlag)
	if err != nil {
		return "", err
	}
	if err := sessionname.ValidateBranch(branch); err != nil {
		if prFlag != "" {
			return "", fmt.Errorf("head branch of PR #%s: %w", prFlag, err)
		}
		return "", err
	}
	return branch, nil
}

func resolveBranchSource(bareRoot, branchFlag, prFlag string) (string, error) {
	if prFlag != "" {
		// On a gitlab.com remote, resolve and fetch the MR source branch via
		// the GitLab head ref instead of the GitHub gh path. Detection is by
		// origin remote URL; any non-gitlab.com remote keeps the GitHub flow
		// below.
		if remoteURL, _ := git.OriginRemoteURL(bareRoot); forge.IsGitLab(remoteURL) {
			fmt.Printf("fetching gitlab.com MR !%s source branch for %s...\n", prFlag, filepath.Base(bareRoot))
			branch, err := git.FetchGitLabMRBranch(bareRoot, prFlag, func(iid string) (string, error) {
				mr, mrErr := gitlab.ViewMR(remoteURL, iid)
				if mrErr != nil {
					return "", mrErr
				}
				return mr.SourceBranch, nil
			})
			if err != nil {
				return "", fmt.Errorf("resolve MR branch: %w", err)
			}
			return branch, nil
		}

		// Fetch latest remote refs so the PR branch is available.
		fmt.Printf("fetching origin for %s...\n", filepath.Base(bareRoot))
		if err := git.FetchRemote(bareRoot); err != nil {
			return "", fmt.Errorf("fetch: %w", err)
		}
		branch, err := git.PRBranch(bareRoot, prFlag)
		if err != nil {
			return "", fmt.Errorf("resolve PR branch: %w", err)
		}
		return branch, nil
	}

	if branchFlag != "" {
		// Refuse a character outside the safe set. Do not let
		// SanitiseBranch remove it without a word.
		if err := sessionname.ValidateBranch(branchFlag); err != nil {
			return "", fmt.Errorf("--branch: %w", err)
		}
		sanitised := git.SanitiseBranch(branchFlag)
		if sanitised == "" {
			return "", fmt.Errorf("branch name %q is empty after sanitisation", branchFlag)
		}
		return sanitised, nil
	}

	// Default: zettelkasten timestamp.
	return time.Now().Format("20060102T1504"), nil
}

// parseModelOverrides converts a slice of "role=model" strings into a map.
// Returns an error if any entry is malformed (missing "=", empty role, or empty
// model). Returns nil map when raw is empty.
func parseModelOverrides(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(raw))
	for _, entry := range raw {
		role, model, ok := strings.Cut(entry, "=")
		if !ok || role == "" || model == "" {
			return nil, fmt.Errorf("invalid --model-override %q: expected role=model (e.g. review-context=google/gemini-2.5-pro)", entry)
		}
		m[role] = model
	}
	return m, nil
}

// generateAbtestPairID returns a random 16-byte hex string to use as a shared
// abtest_pair_id for an --abtest pair. Panics on entropy failure (should never
// happen; os.Getentropy is always available on Linux/Darwin).
func generateAbtestPairID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("prism: entropy failure generating abtest_pair_id: %v", err))
	}
	return hex.EncodeToString(b)
}

// runAbtestSpawn implements `prism spawn --abtest profileA profileB`.
//
// Pre-flight (no side effects):
//  1. Validate harness.
//  2. Load profiles; verify both profile names exist and each has a slot for
//     the planned session role.
//  3. Resolve bare root + branch. The branch is suffixed with the profile name
//     for each session (e.g. my-branch-profileA, my-branch-profileB). If the
//     user passed --branch, that value is the base; otherwise a timestamp is used.
//  4. Resolve isolation mode + concurrency cap.
//
// Execution:
//
//	Two goroutines each call spawnOneAbtest. Both-or-neither semantics: if
//	either goroutine fails, the other's session (if started) is torn down via
//	session.EndSession before the error is returned to the caller.
func runAbtestSpawn(cmd *cobra.Command, profileA, profileB string) error {
	branchFlag, _ := cmd.Flags().GetString("branch")
	prFlag, _ := cmd.Flags().GetString("pr")
	repoFlag, _ := cmd.Flags().GetString("repo")
	agentFlag, _ := cmd.Flags().GetString("agent")
	modelFlag, _ := cmd.Flags().GetString("model")
	variantFlag, _ := cmd.Flags().GetString("variant")
	harnessFlag, _ := cmd.Flags().GetString("harness")
	modelOverrideRaw, _ := cmd.Flags().GetStringArray("model-override")
	modelsByRole, err := parseModelOverrides(modelOverrideRaw)
	if err != nil {
		return err
	}

	if _, ok := harness.Lookup(harnessFlag); !ok {
		return fmt.Errorf("unknown harness %q: valid harnesses: %s", harnessFlag, strings.Join(harness.Names(), ", "))
	}

	promptText, promptSource, err := resolvePromptWithSource(cmd)
	if err != nil {
		return err
	}
	if overrideSource, _ := cmd.Flags().GetString("prompt-source"); overrideSource != "" {
		promptSource = overrideSource
	}
	// Reject an empty prompt at the operator boundary. See
	// the matching check in runSpawn for the proxy-spawn carve-out.
	if promptText == "" && promptSource != "proxy-spawn" {
		return emptyPromptError(cmd, "prism spawn")
	}

	cfg := config.Load()

	isolationMode, err := resolveIsolationMode(cmd, cfg)
	if err != nil {
		return err
	}

	isoCaps := container.CapabilitiesFor(isolationMode)

	if isoCaps.IsContainer {
		iso, isoErr := container.For(isolationMode, container.ConstructorOpts{})
		if isoErr != nil {
			return isoErr
		}
		if err := iso.Available(); err != nil {
			return err
		}
	}

	if err := checkConcurrencyCap(cmd, "spawn", isolationMode); err != nil {
		return err
	}

	// Load profiles — required for --abtest.
	pf, loadErr := config.LoadProfiles()
	if loadErr != nil {
		return fmt.Errorf("--abtest: could not load profiles.json: %w", loadErr)
	}

	// Resolve bare root and base branch.
	bareRoot, err := resolveBareRoot(repoFlag)
	if err != nil {
		return err
	}

	baseBranch, err := resolveBranch(bareRoot, branchFlag, prFlag)
	if err != nil {
		return err
	}

	// The planned session role (for slot validation and agent assignment).
	plannedRole := plannedSpawnRole(agentFlag, baseBranch)

	// Validate both profiles exist and have the required slot BEFORE any
	// side effects (no worktree, no tmux session, no DB row on failure).
	// Also resolve per-leg harness from each profile's slot:
	// --harness flag overrides. When absent, the slot's harness is used.
	type abtestLeg struct {
		profileName string
		branch      string
		harnessName string
	}
	legs := make([]abtestLeg, 0, 2)
	for _, profileName := range []string{profileA, profileB} {
		if err := config.RequireSlot(pf, profileName, plannedRole); err != nil {
			return fmt.Errorf("--abtest profile %q: %w", profileName, err)
		}
		// Pi is the sole harness. Use it directly unless --harness was explicitly set.
		legHarness := harnessFlag
		if !cmd.Flags().Changed("harness") {
			legHarness = "pi"
		}
		if _, ok := harness.Lookup(legHarness); !ok {
			return fmt.Errorf("--abtest profile %q role %q declares unknown harness %q: valid harnesses: %s",
				profileName, plannedRole, legHarness, strings.Join(harness.Names(), ", "))
		}
		legs = append(legs, abtestLeg{
			profileName: profileName,
			branch:      git.SanitiseBranch(baseBranch + "-" + profileName),
			harnessName: legHarness,
		})
	}

	// One budget line for the pair. Both arms count, but the lookup runs
	// once, before either arm starts.
	if err := enforceWorkerSpawnBudget(cmd, plannedRole, cfg, bareRoot, baseBranch); err != nil {
		return err
	}

	pairID := generateAbtestPairID()

	// Fetch once so both legs fork from the same origin/<default> commit.
	forkBase := git.ResolveForkBase(bareRoot)

	// Shared result type for the goroutines.
	type legResult struct {
		sessionName  string
		worktreePath string // populated even on partial success for cleanup
		err          error
	}

	d, dbErr := openDB()
	if dbErr != nil {
		return fmt.Errorf("spawn --abtest: open db: %w", dbErr)
	}
	defer d.Close()

	results := make([]legResult, 2)
	var wg sync.WaitGroup
	var mu sync.Mutex // guards results slice writes from goroutines

	skillsDir := prismSkillsDir()
	skillsManifestHash, skillsHashErr := skills.ComputeManifest(skillsDir)
	if skillsHashErr != nil {
		proglog.Warnf("[prism spawn] warning: could not compute skills manifest hash: %v\n", skillsHashErr)
		skillsManifestHash = ""
	}
	agentRoleFilePath := prismAgentRolePath(plannedRole)
	agentPromptHash, agentHashErr := skills.ComputeAgentPromptHash(agentRoleFilePath)
	if agentHashErr != nil {
		proglog.Warnf("[prism spawn] warning: could not compute agent prompt hash: %v\n", agentHashErr)
		agentPromptHash = ""
	}

	for i, leg := range legs {
		i, leg := i, leg // capture
		wg.Add(1)
		go func() {
			defer wg.Done()
			sn, wt, spawnErr := spawnOneAbtest(cmd, spawnOneAbtestArgs{
				profileName:        leg.profileName,
				branch:             leg.branch,
				pairID:             pairID,
				forkBase:           forkBase,
				bareRoot:           bareRoot,
				agentFlag:          agentFlag,
				promptText:         promptText,
				promptSource:       promptSource,
				modelFlag:          modelFlag,
				variantFlag:        variantFlag,
				harnessFlag:        leg.harnessName,
				isolationMode:      isolationMode,
				isoCaps:            isoCaps,
				cfg:                cfg,
				pf:                 pf,
				modelsByRole:       modelsByRole,
				skillsManifestHash: skillsManifestHash,
				agentPromptHash:    agentPromptHash,
				branchFlag:         branchFlag,
				prFlag:             prFlag,
				d:                  d,
			})
			mu.Lock()
			results[i] = legResult{sessionName: sn, worktreePath: wt, err: spawnErr}
			mu.Unlock()
		}()
	}
	wg.Wait()

	// Both-or-neither: if either leg failed, tear down any session that did start.
	if results[0].err != nil || results[1].err != nil {
		for _, r := range results {
			teardownAbtestLeg(d, bareRoot, r.sessionName, r.worktreePath, r.err == nil)
		}
		// Return the first non-nil error.
		if results[0].err != nil {
			return results[0].err
		}
		return results[1].err
	}

	fmt.Printf("abtest pair %s spawned:\n", pairID[:8])
	for _, r := range results {
		fmt.Printf("  session %q created\n", r.sessionName)
	}
	return nil
}

// Seams for teardownAbtestLeg. Tests replace them so that a test signals no
// process, closes no tmux session, and removes no worktree.
var (
	abtestStopSidecar    = session.EnsureSidecarStopped
	abtestKillTmux       = tmux.KillSession
	abtestRemoveWorktree = git.RemoveWorktree
)

// teardownAbtestLeg is the both-or-neither teardown of one --abtest leg.
// started is true when the leg started its session. It stops the sidecar
// first. When the stop fails, it keeps the tmux session, the row, the port,
// and the worktree, because the process can still use them (#3168). After
// the tmux kill it ends the processes in the sandbox of the session. When
// one still runs, it keeps the row, the port, and the worktree for the same
// reason (#3392).
func teardownAbtestLeg(d *db.DB, bareRoot, sessionName, worktreePath string, started bool) {
	stopFailed := false
	if started && sessionName != "" {
		if !abtestStopSidecar(sessionName, session.SidecarStopTimeout) {
			proglog.Warnf("[prism spawn] warning: sidecar of %q did not stop \u2014 keeping its tmux session, row, port, and worktree\n", sessionName)
			stopFailed = true
		} else {
			_ = abtestKillTmux(sessionName)
			if err := stopSessionSandboxProcs(sessionName); err != nil {
				proglog.Warnf("[prism spawn] warning: %v \u2014 keeping the row, port, and worktree of %q\n", err, sessionName)
				stopFailed = true
			} else if killDBErr := setEndedStoppingReviewChildren(d, sessionName); killDBErr != nil {
				proglog.Warnf("[prism spawn] warning: cleanup DB for %q failed: %v\n", sessionName, killDBErr)
			}
		}
	}
	// Remove the worktree even when sessionName is empty — the worktree may
	// have been created before the session started.
	if worktreePath != "" && !stopFailed {
		if rmErr := abtestRemoveWorktree(bareRoot, worktreePath); rmErr != nil {
			proglog.Warnf("[prism spawn] warning: cleanup worktree %q failed: %v\n", worktreePath, rmErr)
		}
	}
}

// spawnOneAbtestArgs bundles the arguments for spawnOneAbtest.
type spawnOneAbtestArgs struct {
	profileName        string
	branch             string
	pairID             string
	bareRoot           string
	forkBase           string
	agentFlag          string
	promptText         string
	promptSource       string
	modelFlag          string
	variantFlag        string
	harnessFlag        string
	isolationMode      config.IsolationMode
	isoCaps            container.Capabilities
	cfg                config.Config
	pf                 *config.ProfilesFile
	modelsByRole       map[string]string
	skillsManifestHash string
	agentPromptHash    string
	branchFlag         string
	prFlag             string
	d                  *db.DB
}

// spawnOneAbtest spawns a single leg of an --abtest pair. Returns the session
// name, the worktree path (populated even on partial failure for cleanup), and
// any error.
func spawnOneAbtest(cmd *cobra.Command, a spawnOneAbtestArgs) (sessionName, worktreePath string, err error) {
	// Create the worktree.
	created, err := git.CreateWorktreeFrom(a.bareRoot, a.branch, a.forkBase)
	if err != nil {
		return "", "", fmt.Errorf("create worktree for branch %q: %w", a.branch, err)
	}
	worktreePath = created.Path

	// No profile validation here: runAbtestSpawn already ran
	// config.RequireSlot(pf, profileName, plannedRole) for BOTH legs before
	// any side effect, and plannedRole is assigned unconditionally upstream.
	// A second check on this path could never fire.

	sessionName, err = session.NameFor(worktreePath, a.bareRoot)
	if err != nil {
		return "", worktreePath, err
	}
	agentRole := session.DefaultAgent(worktreePath, a.agentFlag)

	h, _ := harness.New(a.harnessFlag, "", nil, "", "")
	isolationFlagRaw, _ := cmd.Flags().GetString("isolation")
	prNumber := 0
	if a.prFlag != "" {
		if n, convErr := strconv.Atoi(a.prFlag); convErr == nil {
			prNumber = n
		}
	}
	spawnOpts := session.SpawnOpts{
		SessionName:  sessionName,
		Repo:         repoFromWorktreePath(worktreePath),
		Worktree:     worktreePath,
		AgentRole:    agentRole,
		Prompt:       a.promptText,
		PromptSource: a.promptSource,
		// InvokerSession for the durable spawn_intent / spawn_failed events
		// SpawnSession writes at the chokepoint. See the main spawn path above
		// for the full rationale.
		InvokerSession: os.Getenv("PRISM_SESSION_NAME"),
		Layout:         session.LayoutFull,
		IsolationMode:  string(a.isolationMode),
		PluginHostPath: a.cfg.SidecarPluginPath,
		RuntimeEnvVars: h.RuntimeEnv(),
		HarnessName:    a.harnessFlag,
		ModelsByRole:   a.modelsByRole,
		// CLI overrides flow through to the tmux pane command.
		Model:      a.modelFlag,
		Variant:    a.variantFlag,
		ForceFresh: true,
		Headless:   true,
		// An investigator gets a read-only worktree; see the main spawn path.
		WorktreeReadOnly: agentRole == "investigate",
		// PIExtensionDir for host-mode pi launches.
		PIExtensionDir:   a.cfg.PIExtensionDir,
		ReadinessTimeout: session.DefaultReadinessTimeout,
		// ── spawn_inputs audit fields ─────────────────────────
		ProfileName:          a.profileName,
		ModelFlag:            a.modelFlag,
		VariantFlag:          a.variantFlag,
		AgentFlag:            a.agentFlag,
		HarnessFlag:          a.harnessFlag,
		IsolationFlag:        isolationFlagRaw,
		PRNumber:             prNumber,
		BranchFlag:           a.branchFlag,
		IgnoreConcurrencyCap: ignoreConcurrencyCapFlagFromCmd(cmd),
		SkillsManifestHash:   a.skillsManifestHash,
		AgentPromptHash:      a.agentPromptHash,
		AbtestPairID:         a.pairID,
		// ────────────────────────────────────────────────────────
		PRRef: a.prFlag,
	}
	// Role-filtered before the SpawnOpts are constructed.
	if a.pf != nil && !a.isoCaps.IsContainer {
		spawnOpts.AgentEnvVars = config.FilterAgentEnvVarsForRole(agentRole, a.pf.AgentEnvVars)
	}
	if hShape, hShapeOK := harness.ShapeOf(a.harnessFlag); hShapeOK && hShape == harness.TransportSocketPipe && string(a.isolationMode) == "host" {
		if pipePath, pipeErr := session.SidecarHarnessPipePath(sessionName); pipeErr == nil {
			spawnOpts.HarnessPipeSockPath = pipePath
		} else {
			proglog.Warnf("[prism spawn --abtest] warning: could not resolve harness pipe path for %q: %v\n", sessionName, pipeErr)
		}
	}

	// SpawnSession is the canonical spawn_inputs writer and includes
	// the abtest_pair_id from SpawnOpts.AbtestPairID. Both legs of the abtest
	// pair share the same a.pairID minted by the caller.
	if err := spawnSessionFn(a.d, spawnOpts); err != nil {
		return "", worktreePath, err
	}

	return sessionName, worktreePath, nil
}
