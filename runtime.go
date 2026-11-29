package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type runtime struct {
	host hostAPI

	mu        sync.Mutex
	runMu     sync.Mutex
	state     persistedState
	latest    plan
	store     stateStore
	postgres  *postgresState
	storeErr  error
	cancel    context.CancelFunc
	done      chan struct{}
	nextProbe *time.Time
	closed    bool
}

func newRuntime(host hostAPI) *runtime {
	statePath := os.Getenv("CREDENTIAL_TIER_ROUTER_STATE_PATH")
	if statePath == "" {
		statePath = filepath.Join("credential-tier-router", "state.json")
	}
	r := &runtime{host: host, store: stateStore{path: statePath}}
	r.postgres, r.storeErr = postgresFromEnv()
	r.state = persistedState{Settings: defaultSettings(), Quota: map[string]quotaSnapshot{}}
	if r.postgres == nil && r.storeErr == nil {
		if state, err := r.store.load(); err == nil {
			r.state = state
		}
	}
	return r
}

func (r *runtime) handle(ctx context.Context, method string, request []byte) []byte {
	switch method {
	case "plugin.register", "plugin.reconfigure":
		cfg, err := decodeLifecycleConfig(request)
		if err != nil {
			return failure("invalid_config", err.Error(), false)
		}
		if err := r.configure(ctx, cfg); err != nil {
			return failure("invalid_config", err.Error(), false)
		}
		return success(registrationResult())
	case "plugin.shutdown":
		r.shutdown()
		return success(map[string]string{"status": "ok"})
	case "management.register":
		return success(managementRegistration())
	case "management.handle":
		return r.handleManagementCall(ctx, request)
	default:
		return failure("invalid_request", fmt.Sprintf("unsupported method %q", method), false)
	}
}

func decodeLifecycleConfig(raw []byte) (settings, error) {
	if len(raw) == 0 {
		return defaultSettings(), nil
	}
	var wire struct {
		ConfigYAML json.RawMessage `json:"config_yaml"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return settings{}, err
	}
	if len(wire.ConfigYAML) == 0 || string(wire.ConfigYAML) == "null" {
		return defaultSettings(), nil
	}
	var encoded string
	if err := json.Unmarshal(wire.ConfigYAML, &encoded); err != nil {
		return settings{}, err
	}
	configBytes, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		configBytes = []byte(encoded)
	}
	return parsePluginConfig(configBytes)
}

func (r *runtime) configure(ctx context.Context, config settings) error {
	if err := config.validate(); err != nil {
		return err
	}
	if r.postgres != nil {
		r.runMu.Lock()
		defer r.runMu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("plugin is shut down")
	}
	if r.storeErr != nil {
		return r.storeErr
	}
	// Host config seeds a new installation; it cannot overwrite saved settings.
	if r.postgres != nil {
		if r.postgres.conn != nil {
			if err := r.postgres.check(ctx); err != nil {
				return err
			}
		} else {
			state, err := r.postgres.open(ctx, config)
			if err != nil {
				return err
			}
			r.state = state
		}
	} else {
		if _, err := os.Stat(r.store.path); errors.Is(err, os.ErrNotExist) {
			r.state.Settings = config
		}
		if err := r.store.save(r.state); err != nil {
			return fmt.Errorf("save state: %w", err)
		}
	}
	r.restartWorkerLocked()
	return nil
}

func (r *runtime) checkStateLocked(ctx context.Context) error {
	if r.closed {
		return errors.New("plugin is shut down")
	}
	if r.storeErr != nil {
		return r.storeErr
	}
	if r.postgres != nil {
		return r.postgres.check(ctx)
	}
	return nil
}

func (r *runtime) checkState(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkStateLocked(ctx)
}

func (r *runtime) saveStateLocked(ctx context.Context, state persistedState) error {
	if r.postgres != nil {
		return r.postgres.save(ctx, state)
	}
	return r.store.save(state)
}

func (r *runtime) restartWorkerLocked() {
	if r.cancel != nil {
		r.cancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.done = make(chan struct{})
	done := r.done
	cfg := r.state.Settings
	if r.postgres != nil {
		r.nextProbe = nil
	}
	go func() {
		defer close(done)
		if !cfg.AutoApply {
			<-ctx.Done()
			return
		}
		timer := time.NewTimer(cfg.interval())
		defer timer.Stop()
		for {
			next := time.Now().UTC().Add(cfg.interval())
			r.mu.Lock()
			if ctx.Err() != nil {
				r.mu.Unlock()
				return
			}
			r.nextProbe = &next
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				runCtx := context.Background()
				if r.postgres != nil {
					runCtx = ctx
				}
				if _, err := r.run(runCtx, true, "Automatic scheduling"); errors.Is(err, errPostgresState) {
					fmt.Fprintln(os.Stderr, "credential-tier-router:", err)
					r.mu.Lock()
					if r.done == done {
						r.nextProbe = nil
					}
					r.mu.Unlock()
					return
				}
				timer.Reset(cfg.interval())
			}
		}
	}()
}

func (r *runtime) shutdown() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	cancel := r.cancel
	done := r.done
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if r.postgres != nil {
		// Do not release the writer session while a host write is in flight.
		r.runMu.Lock()
		r.mu.Lock()
		r.postgres.close()
		r.mu.Unlock()
		r.runMu.Unlock()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

func registrationResult() map[string]any {
	return map[string]any{
		"schema_version": 1,
		"metadata": map[string]any{
			"Name":             "Credential Tiers",
			"Version":          pluginVersion,
			"Author":           "William-zgx",
			"GitHubRepository": "https://github.com/William-zgx/cpa-plugin-credential-tier-router",
			"Description":      "Routes Codex and Antigravity credentials through clear primary, regular, backup, and paused tiers.",
			"ConfigFields":     []any{},
		},
		"capabilities": map[string]bool{"management_api": true},
	}
}

func managementRegistration() map[string]any {
	return map[string]any{
		"routes": []map[string]string{
			{"Method": "GET", "Path": "/plugins/" + pluginID + "/state"},
			{"Method": "POST", "Path": "/plugins/" + pluginID + "/preview"},
			{"Method": "POST", "Path": "/plugins/" + pluginID + "/apply"},
			{"Method": "PUT", "Path": "/plugins/" + pluginID + "/settings"},
		},
		"resources": []map[string]string{{"Path": "/status", "Menu": "Credential Tiers", "Description": "Manage Codex and Antigravity credential tiers."}},
	}
}

func (r *runtime) dashboard(ctx context.Context) (dashboardState, error) {
	r.mu.Lock()
	if err := r.checkStateLocked(ctx); err != nil {
		r.mu.Unlock()
		return dashboardState{}, err
	}
	latest := r.latest
	cfg := r.state.Settings
	history := append([]historyEntry(nil), r.state.History...)
	next := r.nextProbe
	r.mu.Unlock()
	// Old history entries may contain host errors; keep their counts and timestamps.
	for i := range history {
		if strings.HasPrefix(history[i].Summary, "Apply failed:") {
			history[i].Summary = "Apply failed"
		}
	}
	if len(latest.Credentials) == 0 {
		var err error
		latest, err = r.inspect(ctx)
		if err != nil {
			return dashboardState{}, err
		}
	}
	return dashboardState{PluginStatus: "ready", Settings: cfg, Plan: latest, History: history, NextProbeAt: next}, nil
}

func (r *runtime) inspect(ctx context.Context) (plan, error) {
	files, err := r.host.listAuth(ctx)
	if err != nil {
		return plan{}, err
	}
	r.mu.Lock()
	cfg := r.state.Settings
	quotaCache := cloneQuota(r.state.Quota)
	r.mu.Unlock()
	selectedProviders := providerSet(cfg.Providers)
	credentials := make([]credentialState, 0)
	for _, file := range files {
		if !managedAuthFile(file) {
			continue
		}
		provider := providerOf(file)
		if provider == "" || !selectedProviders[provider] {
			continue
		}
		current := tierFromPriority(file.Priority, file.Disabled)
		quota := quotaCache[file.AuthIndex]
		if quota.LastError != "" {
			quota.LastError = quotaCheckFailed
		}
		if quota.Status == "" {
			quota.Status = quotaUnknown
		}
		credentials = append(credentials, credentialState{
			Provider: provider, Account: maskAccount(firstText(file.Email, file.Account, file.Name)), AuthIndex: file.AuthIndex,
			CurrentTier: current, ProposedTier: current, Reason: "Waiting for quota check", Quota: quota,
			Disabled: file.Disabled, Unavailable: file.Unavailable,
		})
	}
	sortCredentials(credentials)
	return plan{GeneratedAt: time.Now().UTC(), Strategy: cfg.Strategy, Credentials: credentials}, nil
}

var errProbeInProgress = errors.New("A quota check is already in progress")

func (r *runtime) run(ctx context.Context, apply bool, trigger string) (plan, error) {
	if !r.runMu.TryLock() {
		return plan{}, errProbeInProgress
	}
	defer r.runMu.Unlock()
	if err := r.checkState(ctx); err != nil {
		return plan{}, err
	}
	files, err := r.host.listAuth(ctx)
	if err != nil {
		return plan{}, err
	}
	r.mu.Lock()
	cfg := r.state.Settings
	cache := cloneQuota(r.state.Quota)
	r.mu.Unlock()
	selectedProviders := providerSet(cfg.Providers)
	now := time.Now().UTC()
	credentials := make([]credentialState, 0)
	for _, file := range files {
		if !managedAuthFile(file) {
			continue
		}
		provider := providerOf(file)
		if provider == "" || !selectedProviders[provider] {
			continue
		}
		current := tierFromPriority(file.Priority, file.Disabled)
		previous := cache[file.AuthIndex]
		quota, probeErr := probeCredential(ctx, r.host, file, cfg, now)
		if probeErr == nil && cfg.useCodexWindowBands(provider) {
			for _, kind := range []string{"5h", "weekly"} {
				_, seen := previous.CodexWindows[kind]
				_, present := quota.CodexWindows[kind]
				if seen && !present {
					probeErr = fmt.Errorf("Previously observed Codex %s window is missing", kind)
					break
				}
			}
		}
		if probeErr != nil {
			quota = failedQuota(previous, cfg.FailureThreshold, now)
		}
		cache[file.AuthIndex] = quota
		proposed, reason := chooseTier(cfg, file, current, quota, now)
		changed := proposed != current && !file.Unavailable && !(file.Disabled && proposed != tierPaused)
		credentials = append(credentials, credentialState{
			Provider: provider, Account: maskAccount(firstText(file.Email, file.Account, file.Name)), AuthIndex: file.AuthIndex,
			CurrentTier: current, ProposedTier: proposed, Reason: reason, Quota: quota,
			Disabled: file.Disabled, Unavailable: file.Unavailable, Changed: changed,
		})
	}
	sortCredentials(credentials)
	result := plan{GeneratedAt: now, Strategy: cfg.Strategy, Credentials: credentials}
	for _, credential := range credentials {
		if credential.Changed {
			result.Changes++
		}
		if credential.Quota.Status == quotaUnknown {
			result.Unknown++
		}
	}
	var applyErr error
	if apply {
		applyErr = r.applyPlan(ctx, files, result)
		if errors.Is(applyErr, errPostgresState) {
			return plan{}, applyErr
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.postgres != nil && r.closed {
		return plan{}, errors.New("plugin is shut down")
	}
	state := r.state
	if applyErr != nil {
		state.addHistory(trigger, result.Changes, 1, "Apply failed")
		if r.postgres != nil {
			if err := r.saveStateLocked(ctx, state); err != nil {
				return plan{}, errors.Join(err, applyErr)
			}
		}
		r.state = state
		return plan{}, applyErr
	}
	if apply {
		state.addHistory(trigger, result.Changes, result.Unknown, historySummary(result))
	}
	state.Quota = cache
	if r.postgres == nil {
		r.state, r.latest = state, result
	}
	if err := r.saveStateLocked(ctx, state); err != nil {
		return plan{}, err
	}
	r.state, r.latest = state, result
	return result, nil
}

const quotaCheckFailed = "Quota check failed"

func failedQuota(previous quotaSnapshot, threshold int, now time.Time) quotaSnapshot {
	failCount := previous.FailCount + 1
	if previous.Remaining != nil && failCount < threshold {
		previous.Status = quotaCached
		previous.FailCount = failCount
		previous.LastError = quotaCheckFailed
		return previous
	}
	status := quotaRetry
	if failCount >= threshold {
		status = quotaUnknown
	}
	// Keep the last window shape for continuity without exposing expired quota.
	expired := quotaSnapshot{ObservedAt: now, Status: status, FailCount: failCount, LastError: quotaCheckFailed}
	if len(previous.CodexWindows) > 0 {
		expired.CodexWindows = make(map[string]*quotaWindow, len(previous.CodexWindows))
		for kind := range previous.CodexWindows {
			expired.CodexWindows[kind] = nil
		}
	}
	return expired
}

func chooseTier(cfg settings, file authFile, current tierName, quota quotaSnapshot, now time.Time) (tierName, string) {
	if file.Unavailable {
		return current, "Credential is unavailable; keeping its current tier"
	}
	if file.Disabled {
		return tierPaused, "Credential was disabled externally; it will not be reactivated automatically"
	}
	if quota.Status == quotaUnknown || quota.Status == quotaRetry || quota.Remaining == nil {
		return current, "Quota is temporarily unknown; keeping the current tier"
	}
	if cfg.useCodexWindowBands(providerOf(file)) {
		return chooseCodexWindowTier(cfg, current, quota)
	}
	remaining := *quota.Remaining
	if remaining <= 0 {
		return tierPaused, "Quota exhausted; waiting for reset"
	}
	switch cfg.Strategy {
	case strategyRotate:
		return tierRegular, "Healthy credentials rotate at the same tier"
	case strategyReset:
		if quota.ResetAt != nil && quota.ResetAt.After(now) && quota.ResetAt.Sub(now) <= 24*time.Hour {
			return tierPrimary, "Quota resets within 24 hours and has remaining capacity"
		}
		return tierRegular, "Healthy credential in regular use"
	case strategyManual:
		if selected, ok := cfg.ManualTiers[file.AuthIndex]; ok {
			return selected, "Manually assigned"
		}
		return current, "No manual tier selected"
	default:
		switch {
		case remaining >= 50:
			return tierPrimary, "At least 50% quota remaining"
		case remaining >= 20:
			return tierRegular, "20%–49% quota remaining"
		default:
			return tierBackup, "1%–19% quota remaining"
		}
	}
}

func chooseCodexWindowTier(cfg settings, current tierName, quota quotaSnapshot) (tierName, string) {
	var reasons []string
	selected := tierPrimary
	for _, band := range []struct {
		kind, label      string
		primary, regular int
	}{
		{"5h", "5-hour", cfg.Codex5hPrimaryMin, cfg.Codex5hRegularMin},
		{"weekly", "Weekly", cfg.CodexWeeklyPrimaryMin, cfg.CodexWeeklyRegularMin},
	} {
		window := quota.CodexWindows[band.kind]
		if window == nil {
			continue
		}
		var tier tierName
		switch {
		case window.Remaining <= 0:
			tier = tierPaused
		case window.Remaining >= band.primary:
			tier = tierPrimary
		case window.Remaining >= band.regular:
			tier = tierRegular
		default:
			tier = tierBackup
		}
		if tier.priority() < selected.priority() {
			selected = tier
		}
		reasons = append(reasons, fmt.Sprintf("%s: %d%% remaining (%s)", band.label, window.Remaining, tier))
	}
	if len(reasons) == 0 {
		return current, "Waiting for Codex window quota; keeping the current tier"
	}
	if quota.CodexLimitReached {
		return tierPaused, "Codex reports a quota limit; waiting for reset"
	}
	return selected, strings.Join(reasons, "; ")
}

func (r *runtime) applyPlan(ctx context.Context, files []authFile, result plan) error {
	byIndex := make(map[string]authFile, len(files))
	for _, file := range files {
		byIndex[file.AuthIndex] = file
	}
	for _, credential := range result.Credentials {
		if !credential.Changed {
			continue
		}
		file := byIndex[credential.AuthIndex]
		document, err := r.host.getAuth(ctx, credential.AuthIndex)
		if err != nil {
			return err
		}
		var root map[string]any
		if err := json.Unmarshal(document.JSON, &root); err != nil {
			return err
		}
		root["priority"] = credential.ProposedTier.priority()
		// Paused is implemented as a non-selectable priority, not a hard disable.
		// That lets a depleted credential automatically return after quota reset.
		if _, exists := root["disabled"]; !exists {
			root["disabled"] = false
		}
		root["credential_tier_router"] = map[string]any{
			"managed": true, "tier": credential.ProposedTier, "updated_at": time.Now().UTC().Format(time.RFC3339),
		}
		updated, err := json.Marshal(root)
		if err != nil {
			return err
		}
		if r.postgres != nil {
			if err := r.checkState(ctx); err != nil {
				return err
			}
		}
		if err := r.host.saveAuth(ctx, firstText(document.Name, file.Name), updated); err != nil {
			return err
		}
	}
	return nil
}

func (r *runtime) updateSettings(ctx context.Context, next settings) error {
	if r.postgres != nil {
		r.runMu.Lock()
		defer r.runMu.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("plugin is shut down")
	}
	if r.storeErr != nil {
		return r.storeErr
	}
	state := r.state
	state.Settings = next
	if err := r.saveStateLocked(ctx, state); err != nil {
		return err
	}
	r.state = state
	r.latest = plan{}
	r.restartWorkerLocked()
	return nil
}

func (s *persistedState) addHistory(trigger string, changes, errorsCount int, summary string) {
	entry := historyEntry{At: time.Now().UTC(), Trigger: trigger, Summary: summary, Changes: changes, Errors: errorsCount}
	s.History = append([]historyEntry{entry}, s.History...)
	if len(s.History) > 12 {
		s.History = s.History[:12]
	}
}

func historySummary(result plan) string {
	if result.Changes == 0 {
		return "Quota check complete; no credentials need changes"
	}
	return fmt.Sprintf("Updated %d credentials; new priorities mainly affect future requests", result.Changes)
}

func cloneQuota(source map[string]quotaSnapshot) map[string]quotaSnapshot {
	out := make(map[string]quotaSnapshot, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

func providerSet(providers []string) map[string]bool {
	out := map[string]bool{}
	for _, provider := range providers {
		out[provider] = true
	}
	return out
}

func maskAccount(account string) string {
	account = strings.TrimSpace(account)
	if at := strings.Index(account, "@"); at > 1 {
		name := account[:at]
		domain := account[at:]
		if len(name) > 2 {
			name = name[:2] + strings.Repeat("•", min(5, len(name)-2))
		}
		return name + domain
	}
	if len(account) <= 5 {
		return account
	}
	return account[:3] + "•••" + account[len(account)-2:]
}

func sortCredentials(credentials []credentialState) {
	sort.SliceStable(credentials, func(i, j int) bool {
		if credentials[i].Provider != credentials[j].Provider {
			return credentials[i].Provider < credentials[j].Provider
		}
		return credentials[i].Account < credentials[j].Account
	})
}

func success(result any) []byte {
	raw, err := json.Marshal(result)
	if err != nil {
		return failure("internal_error", err.Error(), false)
	}
	envelope, _ := json.Marshal(map[string]any{"ok": true, "result": json.RawMessage(raw)})
	return envelope
}

func failure(code, message string, retryable bool) []byte {
	raw, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": message, "retryable": retryable}})
	return raw
}
