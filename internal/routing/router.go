package routing

import (
	"context"
	"errors"
	"math/rand/v2"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lucasdevco/tokenhub/internal/protocol"
)

var ErrNoAvailableChannel = errors.New("routing: no available channel for model")

type RouterOptions struct {
	MaxAttempts int
	Circuit     CircuitConfig
	Affinity    AffinityConfig
	Now         func() time.Time
	RandIntn    func(int) int
}

type PrecheckQuery struct {
	TenantID string
	Group    string
	Model    string
	Format   protocol.Format
}

type PrecheckResult struct {
	MaxAttempts        int
	MaxGroupMultiplier float64
}

type TriedTarget struct {
	ChannelID string
	KeyID     string
}

type SelectQuery struct {
	TenantID     string
	Group        string
	Model        string
	AffinityKey  string
	Format       protocol.Format
	AttemptIndex int
	Exclude      []TriedTarget
}

type ProbeTarget struct {
	ChannelID    string
	ChannelName  string
	KeyID        string
	Format       protocol.Format
	BaseURL      string
	AuthHeader   string
	AuthValue    string
	ProxyEnabled *bool
}

type compiledChannel struct {
	Channel
	rules []compiledModelRule
	keys  []ChannelKey
}

func (c *compiledChannel) supportsModel(model string) bool {
	if _, ok := c.ModelMapping[model]; ok {
		return true
	}
	if len(c.rules) == 0 {
		return true
	}
	for _, r := range c.rules {
		if r.matches(model) {
			return true
		}
	}
	return false
}

// Snapshot is an immutable routing table swapped atomically via atomic.Pointer.
type Snapshot struct {
	Version  int64
	Groups   map[string]Group
	Channels []*compiledChannel // sorted by Priority DESC, ID ASC
	ByGroup  map[string][]*compiledChannel
}

// Router serves lock-free routing decisions from an immutable *Snapshot while
// tracking circuit-breaker health and tenant-scoped affinity in memory.
// Router is safe for concurrent use by multiple goroutines.
type Router struct {
	repo        *Repository
	snapshot    atomic.Pointer[Snapshot]
	health      *healthTracker
	affinity    *affinityCache
	version     atomic.Int64
	keyCursor   atomic.Uint64
	maxAttempts int
	now         func() time.Time
	randIntn    func(int) int
}

func NewRouter(repo *Repository, opts RouterOptions) *Router {
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	randFn := opts.RandIntn
	if randFn == nil {
		randFn = rand.IntN
	}
	r := &Router{
		repo:        repo,
		health:      newHealthTracker(opts.Circuit),
		affinity:    newAffinityCache(opts.Affinity),
		maxAttempts: maxAttempts,
		now:         nowFn,
		randIntn:    randFn,
	}
	r.snapshot.Store(&Snapshot{
		Groups:  map[string]Group{"default": {ID: "default", Name: "Default", Multiplier: 1.0, Enabled: true}},
		ByGroup: map[string][]*compiledChannel{},
	})
	return r
}

// Version returns the monotonically increasing snapshot version.
func (r *Router) Version() int64 { return r.version.Load() }

// Reload loads all groups, channels, and keys from Core DB and atomically publishes a new immutable Snapshot.
func (r *Router) Reload(ctx context.Context) (int64, error) {
	if r.repo == nil {
		return r.Version(), nil
	}
	groups, err := r.repo.ListGroups(ctx)
	if err != nil {
		return 0, err
	}
	channels, err := r.repo.ListChannels(ctx)
	if err != nil {
		return 0, err
	}
	keys, err := r.repo.ListChannelKeys(ctx)
	if err != nil {
		return 0, err
	}
	return r.LoadSnapshot(groups, channels, keys), nil
}

// LoadSnapshot compiles groups, channels, and keys into a new immutable Snapshot
// and swaps it atomically without blocking concurrent readers.
func (r *Router) LoadSnapshot(groups []Group, channels []Channel, keys []ChannelKey) int64 {
	groupMap := make(map[string]Group, len(groups)+1)
	groupMap["default"] = Group{ID: "default", Name: "Default", Multiplier: 1.0, Enabled: true}
	for _, g := range groups {
		if g.Multiplier <= 0 {
			g.Multiplier = 1.0
		}
		groupMap[g.ID] = g
	}

	keysByChannel := make(map[string][]ChannelKey)
	for _, k := range keys {
		if !k.Enabled {
			continue
		}
		if k.Weight <= 0 {
			k.Weight = 100
		}
		keysByChannel[k.ChannelID] = append(keysByChannel[k.ChannelID], k)
	}

	compiled := make([]*compiledChannel, 0, len(channels))
	byGroup := make(map[string][]*compiledChannel)
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		if ch.GroupID == "" {
			ch.GroupID = "default"
		}
		if ch.Weight <= 0 {
			ch.Weight = 100
		}
		chKeys := keysByChannel[ch.ID]
		if len(chKeys) == 0 {
			continue
		}
		cc := &compiledChannel{
			Channel: ch,
			rules:   compileModelRules(ch.Models),
			keys:    chKeys,
		}
		compiled = append(compiled, cc)
		byGroup[ch.GroupID] = append(byGroup[ch.GroupID], cc)
	}

	sortChannels := func(list []*compiledChannel) {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].Priority != list[j].Priority {
				return list[i].Priority > list[j].Priority
			}
			return list[i].ID < list[j].ID
		})
	}
	sortChannels(compiled)
	for _, list := range byGroup {
		sortChannels(list)
	}

	ver := r.version.Add(1)
	r.snapshot.Store(&Snapshot{
		Version:  ver,
		Groups:   groupMap,
		Channels: compiled,
		ByGroup:  byGroup,
	})
	return ver
}

// Precheck performs a pure in-memory snapshot check confirming at least one healthy
// (channel, key) exists for (group, model) and returns bounded MaxAttempts and MaxGroupMultiplier.
func (r *Router) Precheck(_ context.Context, q PrecheckQuery) (PrecheckResult, error) {
	snap := r.snapshot.Load()
	groupID := normalizeGroup(q.Group)
	if g, ok := snap.Groups[groupID]; ok && !g.Enabled {
		return PrecheckResult{}, ErrNoAvailableChannel
	}
	now := r.now()
	totalHealthyPairs := 0
	for _, ch := range snap.ByGroup[groupID] {
		if !ch.supportsModel(q.Model) {
			continue
		}
		for _, k := range ch.keys {
			if r.health.IsKeyAvailable(ch.ID, k.ID, now) {
				totalHealthyPairs++
			}
		}
	}
	if totalHealthyPairs == 0 {
		return PrecheckResult{}, ErrNoAvailableChannel
	}
	mult := 1.0
	if g, ok := snap.Groups[groupID]; ok && g.Multiplier > 0 {
		mult = g.Multiplier
	}
	return PrecheckResult{
		MaxAttempts:        min(totalHealthyPairs, r.maxAttempts),
		MaxGroupMultiplier: mult,
	}, nil
}

// Select picks the next healthy (channel, key) target from the immutable snapshot.
func (r *Router) Select(_ context.Context, q SelectQuery) (protocol.Target, error) {
	snap := r.snapshot.Load()
	groupID := normalizeGroup(q.Group)
	if g, ok := snap.Groups[groupID]; ok && !g.Enabled {
		return protocol.Target{}, ErrNoAvailableChannel
	}

	excluded := make(map[keyCoord]bool, len(q.Exclude))
	for _, ex := range q.Exclude {
		excluded[keyCoord{channelID: ex.ChannelID, keyID: ex.KeyID}] = true
	}

	now := r.now()
	var candidates []weightedEligible
	for _, ch := range snap.ByGroup[groupID] {
		if !ch.supportsModel(q.Model) {
			continue
		}
		var healthyKeys []ChannelKey
		for _, k := range ch.keys {
			if excluded[keyCoord{channelID: ch.ID, keyID: k.ID}] {
				continue
			}
			if r.health.IsKeyAvailable(ch.ID, k.ID, now) {
				healthyKeys = append(healthyKeys, k)
			}
		}
		if len(healthyKeys) > 0 {
			candidates = append(candidates, weightedEligible{ch: ch, keys: healthyKeys})
		}
	}
	if len(candidates) == 0 {
		return protocol.Target{}, ErrNoAvailableChannel
	}

	var chosen weightedEligible
	found := false

	// 1. Prefer tenant-scoped affinity channel when still healthy and not excluded.
	if q.AffinityKey != "" {
		if preferredID, ok := r.affinity.Get(q.TenantID, groupID, q.Model, q.AffinityKey, now); ok {
			for _, cand := range candidates {
				if cand.ch.ID == preferredID {
					chosen = cand
					found = true
					break
				}
			}
		}
	}

	// 2. Otherwise pick from the highest-priority tier using weighted selection.
	if !found {
		topPriority := candidates[0].ch.Priority
		tier := candidates[:0]
		for _, cand := range candidates {
			if cand.ch.Priority == topPriority {
				tier = append(tier, cand)
			}
		}
		chosen = pickWeightedChannel(tier, r.randIntn)
	}

	key := r.pickKey(chosen.keys)
	mult := 1.0
	if g, ok := snap.Groups[groupID]; ok && g.Multiplier > 0 {
		mult = g.Multiplier
	}
	return buildTarget(chosen.ch.Channel, key, q.Model, mult), nil
}

func pickWeightedChannel[T interface{ weight() int }](items []T, randIntn func(int) int) T {
	if len(items) == 1 {
		return items[0]
	}
	total := 0
	for _, item := range items {
		w := item.weight()
		if w <= 0 {
			w = 1
		}
		total += w
	}
	pick := randIntn(total)
	acc := 0
	for _, item := range items {
		w := item.weight()
		if w <= 0 {
			w = 1
		}
		acc += w
		if pick < acc {
			return item
		}
	}
	return items[len(items)-1]
}

// Local wrapper to satisfy pickWeightedChannel without extra allocations.
type weightedEligible struct {
	ch   *compiledChannel
	keys []ChannelKey
}

func (w weightedEligible) weight() int { return w.ch.Weight }

func (r *Router) pickKey(keys []ChannelKey) ChannelKey {
	if len(keys) == 1 {
		return keys[0]
	}
	// Weighted round-robin across healthy keys in the channel's key pool.
	total := 0
	for _, k := range keys {
		w := k.Weight
		if w <= 0 {
			w = 1
		}
		total += w
	}
	slot := int(r.keyCursor.Add(1)-1) % total
	acc := 0
	for _, k := range keys {
		w := k.Weight
		if w <= 0 {
			w = 1
		}
		acc += w
		if slot < acc {
			return k
		}
	}
	return keys[0]
}

func buildTarget(ch Channel, key ChannelKey, clientModel string, groupMult float64) protocol.Target {
	upstreamModel := clientModel
	if mapped, ok := ch.ModelMapping[clientModel]; ok && strings.TrimSpace(mapped) != "" {
		upstreamModel = strings.TrimSpace(mapped)
	}
	authValue := formatAuthValue(ch.Format, ch.AuthHeader, key.APIKey)
	proxyEnabled := ch.ProxyEnabled
	var extra map[string]string
	if len(ch.ExtraHeaders) > 0 {
		extra = make(map[string]string, len(ch.ExtraHeaders))
		for k, v := range ch.ExtraHeaders {
			extra[k] = v
		}
	}
	return protocol.Target{
		ChannelID:       ch.ID,
		ChannelName:     ch.Name,
		KeyID:           key.ID,
		Format:          ch.Format,
		BaseURL:         ch.BaseURL,
		AuthHeader:      ch.AuthHeader,
		AuthValue:       authValue,
		UpstreamModel:   upstreamModel,
		GroupMultiplier: groupMult,
		ProxyEnabled:    &proxyEnabled,
		ExtraHeaders:    extra,
	}
}

func formatAuthValue(format protocol.Format, authHeader, apiKey string) string {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return ""
	}
	if format != protocol.FormatAnthropicMessages && format != protocol.FormatGemini && format != protocol.FormatPassthrough &&
		(authHeader == "" || strings.EqualFold(authHeader, "Authorization")) {
		if !strings.Contains(apiKey, " ") {
			return "Bearer " + apiKey
		}
	}
	return apiKey
}

// RecordOutcome updates circuit breaker state for target based on attempt outcome.
func (r *Router) RecordOutcome(target protocol.Target, report protocol.ExecutionReport, err error) {
	if err == nil {
		r.health.RecordSuccess(target.ChannelID, target.KeyID)
		return
	}
	// Do not penalize upstream health for client cancellations or client 400 validation errors.
	if errors.Is(err, context.Canceled) {
		return
	}
	status := report.UpstreamStatus
	var upErr *protocol.UpstreamError
	if errors.As(err, &upErr) && upErr.StatusCode > 0 {
		status = upErr.StatusCode
	}
	if status >= 400 && status < 500 && status != httpStatusUnauthorized && status != httpStatusForbidden && status != httpStatusTooManyRequests && status != httpStatusRequestTimeout {
		return
	}
	r.health.RecordFailure(target.ChannelID, target.KeyID, status, err, r.now())
}

const (
	httpStatusUnauthorized   = 401
	httpStatusForbidden      = 403
	httpStatusRequestTimeout = 408
	httpStatusTooManyRequests = 429
)

// RecordOutcomeWithAffinity updates circuit state and records tenant-scoped channel affinity on success.
func (r *Router) RecordOutcomeWithAffinity(tenantID, group, model, affinityKey string, target protocol.Target, report protocol.ExecutionReport, err error) {
	r.RecordOutcome(target, report, err)
	if err == nil && affinityKey != "" {
		r.affinity.Set(tenantID, normalizeGroup(group), model, affinityKey, target.ChannelID, r.now())
	}
}

// ListModels returns sorted distinct model names advertised by enabled channels in group.
func (r *Router) ListModels(group string) []string {
	snap := r.snapshot.Load()
	groupID := normalizeGroup(group)
	seen := make(map[string]bool)
	var models []string
	for _, ch := range snap.ByGroup[groupID] {
		for _, m := range ch.Models {
			m = strings.TrimSpace(m)
			if m == "" || m == "*" || strings.HasPrefix(m, "re:") || seen[m] {
				continue
			}
			seen[m] = true
			models = append(models, m)
		}
		for alias := range ch.ModelMapping {
			alias = strings.TrimSpace(alias)
			if alias == "" || seen[alias] {
				continue
			}
			seen[alias] = true
			models = append(models, alias)
		}
	}
	sort.Strings(models)
	return models
}

// HealthSnapshot returns the current in-memory circuit-breaker states.
func (r *Router) HealthSnapshot() []HealthStatus {
	return r.health.Snapshot(r.now())
}

// OpenCircuitCount returns the number of currently open upstream key circuits.
func (r *Router) OpenCircuitCount() int64 {
	var open int64
	for _, st := range r.health.Snapshot(r.now()) {
		if st.Open {
			open++
		}
	}
	return open
}

// ProbeTargets returns enabled (channel, key) targets for active health probing.
// When onlyUnhealthy is true, only currently open/tripped keys are returned.
func (r *Router) ProbeTargets(onlyUnhealthy bool) []ProbeTarget {
	snap := r.snapshot.Load()
	now := r.now()
	var targets []ProbeTarget
	for _, ch := range snap.Channels {
		for _, k := range ch.keys {
			if onlyUnhealthy && r.health.IsKeyAvailable(ch.ID, k.ID, now) {
				continue
			}
			proxyEnabled := ch.ProxyEnabled
			targets = append(targets, ProbeTarget{
				ChannelID:    ch.ID,
				ChannelName:  ch.Name,
				KeyID:        k.ID,
				Format:       ch.Format,
				BaseURL:      ch.BaseURL,
				AuthHeader:   ch.AuthHeader,
				AuthValue:    formatAuthValue(ch.Format, ch.AuthHeader, k.APIKey),
				ProxyEnabled: &proxyEnabled,
			})
		}
	}
	return targets
}

// RecordProbeResult updates circuit state from an active background health probe.
func (r *Router) RecordProbeResult(channelID, keyID string, healthy bool, err error) {
	r.health.RecordProbe(channelID, keyID, healthy, err, r.now())
}

func normalizeGroup(group string) string {
	group = strings.TrimSpace(group)
	if group == "" {
		return "default"
	}
	return group
}
