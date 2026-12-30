// Package routing manages upstream channels, multi-key pools, groups, model
// matching/mapping, priority/weighted scheduling, tenant-scoped affinity,
// in-memory circuit breakers, and lock-free immutable snapshot hot reloads.
package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lucasdevco/tokenhub/internal/infra/db"
	"github.com/lucasdevco/tokenhub/internal/protocol"
	pgstore "github.com/lucasdevco/tokenhub/internal/routing/internal/store/postgres"
	sqlitestore "github.com/lucasdevco/tokenhub/internal/routing/internal/store/sqlite"
)

// Group defines a routing & billing multiplier group (e.g. "default", "vip").
type Group struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Multiplier float64 `json:"multiplier"`
	Enabled    bool    `json:"enabled"`
	UpdatedAt  int64   `json:"updated_at"`
}

// Channel defines an upstream provider endpoint and its routing metadata.
type Channel struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Format       protocol.Format   `json:"format"`
	BaseURL      string            `json:"base_url"`
	AuthHeader   string            `json:"auth_header,omitempty"`
	GroupID      string            `json:"group_id"`
	Priority     int               `json:"priority"`
	Weight       int               `json:"weight"`
	Enabled      bool              `json:"enabled"`
	ProxyEnabled bool              `json:"proxy_enabled"`
	Models       []string          `json:"models"`
	ModelMapping map[string]string `json:"model_mapping,omitempty"`
	ExtraHeaders map[string]string `json:"extra_headers,omitempty"`
	UpdatedAt    int64             `json:"updated_at"`
}

// ChannelKey is one upstream API credential inside a channel's multi-key pool.
type ChannelKey struct {
	ID        string `json:"id"`
	ChannelID string `json:"channel_id"`
	Name      string `json:"name,omitempty"`
	APIKey    string `json:"api_key"`
	Weight    int    `json:"weight"`
	Enabled   bool   `json:"enabled"`
	UpdatedAt int64  `json:"updated_at"`
}

// ValidateModelRule validates a model pattern: exact name, "*", or "re:<regex>".
func ValidateModelRule(rule string) error {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return errors.New("routing: model rule must not be empty")
	}
	if pattern, ok := strings.CutPrefix(rule, "re:"); ok {
		if pattern == "" {
			return errors.New("routing: regex model rule must not be empty")
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return fmt.Errorf("routing: invalid regex model rule %q: %w", rule, err)
		}
	}
	return nil
}

type compiledModelRule struct {
	raw   string
	wild  bool
	regex *regexp.Regexp
}

func compileModelRules(rules []string) []compiledModelRule {
	out := make([]compiledModelRule, 0, len(rules))
	for _, raw := range rules {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if raw == "*" {
			out = append(out, compiledModelRule{raw: raw, wild: true})
			continue
		}
		if pattern, ok := strings.CutPrefix(raw, "re:"); ok {
			if re, err := regexp.Compile(pattern); err == nil {
				out = append(out, compiledModelRule{raw: raw, regex: re})
			}
			continue
		}
		out = append(out, compiledModelRule{raw: raw})
	}
	return out
}

func (r compiledModelRule) matches(model string) bool {
	if r.wild {
		return true
	}
	if r.regex != nil {
		return r.regex.MatchString(model)
	}
	return r.raw == model
}

// Repository persists routing configuration in Core DB (SQLite or PostgreSQL).
type Repository struct {
	store *db.Store
	sq    *sqlitestore.Queries
	pg    *pgstore.Queries
}

func NewRepository(store *db.Store) (*Repository, error) {
	if store == nil {
		return nil, errors.New("routing: db store must not be nil")
	}
	return &Repository{
		store: store,
		sq:    sqlitestore.New(store.DB()),
		pg:    pgstore.New(store.DB()),
	}, nil
}

func (r *Repository) ListGroups(ctx context.Context) ([]Group, error) {
	if r.store.Dialect() == db.DialectPostgres {
		rows, err := r.pg.ListGroups(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]Group, 0, len(rows))
		for _, row := range rows {
			out = append(out, Group{
				ID: row.ID, Name: row.Name, Multiplier: row.Multiplier,
				Enabled: row.Enabled != 0, UpdatedAt: row.UpdatedAt,
			})
		}
		return out, nil
	}
	rows, err := r.sq.ListGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Group, 0, len(rows))
	for _, row := range rows {
		out = append(out, Group{
			ID: row.ID, Name: row.Name, Multiplier: row.Multiplier,
			Enabled: row.Enabled != 0, UpdatedAt: row.UpdatedAt,
		})
	}
	return out, nil
}

func (r *Repository) SaveGroup(ctx context.Context, g Group) error {
	return r.store.InTx(ctx, func(tx db.Tx) error { return r.SaveGroupTx(ctx, tx, g) })
}

func (r *Repository) SaveGroupTx(ctx context.Context, tx db.Tx, g Group) error {
	if strings.TrimSpace(g.ID) == "" {
		return errors.New("routing: group id is required")
	}
	if g.Name == "" {
		g.Name = g.ID
	}
	if g.Multiplier <= 0 {
		g.Multiplier = 1.0
	}
	if g.UpdatedAt == 0 {
		g.UpdatedAt = time.Now().UTC().UnixMilli()
	}
	if tx.Dialect() == db.DialectPostgres {
		return r.pg.WithTx(tx.SQLTx()).UpsertGroup(ctx, pgstore.UpsertGroupParams{
			ID: g.ID, Name: g.Name, Multiplier: g.Multiplier,
			Enabled: boolToInt32(g.Enabled), UpdatedAt: g.UpdatedAt,
		})
	}
	return r.sq.WithTx(tx.SQLTx()).UpsertGroup(ctx, sqlitestore.UpsertGroupParams{
		ID: g.ID, Name: g.Name, Multiplier: g.Multiplier,
		Enabled: boolToInt64(g.Enabled), UpdatedAt: g.UpdatedAt,
	})
}

func (r *Repository) DeleteGroupTx(ctx context.Context, tx db.Tx, id string) error {
	if tx.Dialect() == db.DialectPostgres {
		return r.pg.WithTx(tx.SQLTx()).DeleteGroup(ctx, id)
	}
	return r.sq.WithTx(tx.SQLTx()).DeleteGroup(ctx, id)
}

func (r *Repository) ListChannels(ctx context.Context) ([]Channel, error) {
	if r.store.Dialect() == db.DialectPostgres {
		rows, err := r.pg.ListChannels(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]Channel, 0, len(rows))
		for _, row := range rows {
			out = append(out, decodeChannelRow(row.ID, row.Name, row.Format, row.BaseUrl, row.AuthHeader, row.GroupID, int(row.Priority), int(row.Weight), row.Enabled != 0, row.ProxyEnabled != 0, row.ModelsJson, row.ModelMappingJson, row.ExtraHeadersJson, row.UpdatedAt))
		}
		return out, nil
	}
	rows, err := r.sq.ListChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Channel, 0, len(rows))
	for _, row := range rows {
		out = append(out, decodeChannelRow(row.ID, row.Name, row.Format, row.BaseUrl, row.AuthHeader, row.GroupID, int(row.Priority), int(row.Weight), row.Enabled != 0, row.ProxyEnabled != 0, row.ModelsJson, row.ModelMappingJson, row.ExtraHeadersJson, row.UpdatedAt))
	}
	return out, nil
}

func (r *Repository) GetChannel(ctx context.Context, id string) (Channel, error) {
	if r.store.Dialect() == db.DialectPostgres {
		row, err := r.pg.GetChannel(ctx, id)
		if err != nil {
			return Channel{}, err
		}
		return decodeChannelRow(row.ID, row.Name, row.Format, row.BaseUrl, row.AuthHeader, row.GroupID, int(row.Priority), int(row.Weight), row.Enabled != 0, row.ProxyEnabled != 0, row.ModelsJson, row.ModelMappingJson, row.ExtraHeadersJson, row.UpdatedAt), nil
	}
	row, err := r.sq.GetChannel(ctx, id)
	if err != nil {
		return Channel{}, err
	}
	return decodeChannelRow(row.ID, row.Name, row.Format, row.BaseUrl, row.AuthHeader, row.GroupID, int(row.Priority), int(row.Weight), row.Enabled != 0, row.ProxyEnabled != 0, row.ModelsJson, row.ModelMappingJson, row.ExtraHeadersJson, row.UpdatedAt), nil
}

func (r *Repository) SaveChannel(ctx context.Context, ch Channel) error {
	return r.store.InTx(ctx, func(tx db.Tx) error { return r.SaveChannelTx(ctx, tx, ch) })
}

func (r *Repository) SaveChannelTx(ctx context.Context, tx db.Tx, ch Channel) error {
	if strings.TrimSpace(ch.ID) == "" || strings.TrimSpace(ch.BaseURL) == "" {
		return errors.New("routing: channel id and base_url are required")
	}
	for _, rule := range ch.Models {
		if err := ValidateModelRule(rule); err != nil {
			return err
		}
	}
	if ch.Name == "" {
		ch.Name = ch.ID
	}
	if ch.Format == "" {
		ch.Format = protocol.FormatOpenAIChat
	}
	if ch.GroupID == "" {
		ch.GroupID = "default"
	}
	if ch.Weight <= 0 {
		ch.Weight = 100
	}
	if ch.UpdatedAt == 0 {
		ch.UpdatedAt = time.Now().UTC().UnixMilli()
	}
	modelsJSON := marshalJSONOrDefault(ch.Models, "[]")
	mappingJSON := marshalJSONOrDefault(ch.ModelMapping, "{}")
	headersJSON := marshalJSONOrDefault(ch.ExtraHeaders, "{}")

	if tx.Dialect() == db.DialectPostgres {
		return r.pg.WithTx(tx.SQLTx()).UpsertChannel(ctx, pgstore.UpsertChannelParams{
			ID: ch.ID, Name: ch.Name, Format: string(ch.Format), BaseUrl: ch.BaseURL,
			AuthHeader: ch.AuthHeader, GroupID: ch.GroupID, Priority: int32(ch.Priority),
			Weight: int32(ch.Weight), Enabled: boolToInt32(ch.Enabled),
			ProxyEnabled: boolToInt32(ch.ProxyEnabled), ModelsJson: modelsJSON,
			ModelMappingJson: mappingJSON, ExtraHeadersJson: headersJSON, UpdatedAt: ch.UpdatedAt,
		})
	}
	return r.sq.WithTx(tx.SQLTx()).UpsertChannel(ctx, sqlitestore.UpsertChannelParams{
		ID: ch.ID, Name: ch.Name, Format: string(ch.Format), BaseUrl: ch.BaseURL,
		AuthHeader: ch.AuthHeader, GroupID: ch.GroupID, Priority: int64(ch.Priority),
		Weight: int64(ch.Weight), Enabled: boolToInt64(ch.Enabled),
		ProxyEnabled: boolToInt64(ch.ProxyEnabled), ModelsJson: modelsJSON,
		ModelMappingJson: mappingJSON, ExtraHeadersJson: headersJSON, UpdatedAt: ch.UpdatedAt,
	})
}

func (r *Repository) DeleteChannel(ctx context.Context, id string) error {
	return r.store.InTx(ctx, func(tx db.Tx) error { return r.DeleteChannelTx(ctx, tx, id) })
}

func (r *Repository) DeleteChannelTx(ctx context.Context, tx db.Tx, id string) error {
	if tx.Dialect() == db.DialectPostgres {
		return r.pg.WithTx(tx.SQLTx()).DeleteChannel(ctx, id)
	}
	return r.sq.WithTx(tx.SQLTx()).DeleteChannel(ctx, id)
}

func (r *Repository) ListChannelKeys(ctx context.Context) ([]ChannelKey, error) {
	if r.store.Dialect() == db.DialectPostgres {
		rows, err := r.pg.ListChannelKeys(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]ChannelKey, 0, len(rows))
		for _, row := range rows {
			out = append(out, ChannelKey{
				ID: row.ID, ChannelID: row.ChannelID, Name: row.Name,
				APIKey: row.ApiKey, Weight: int(row.Weight), Enabled: row.Enabled != 0, UpdatedAt: row.UpdatedAt,
			})
		}
		return out, nil
	}
	rows, err := r.sq.ListChannelKeys(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ChannelKey, 0, len(rows))
	for _, row := range rows {
		out = append(out, ChannelKey{
			ID: row.ID, ChannelID: row.ChannelID, Name: row.Name,
			APIKey: row.ApiKey, Weight: int(row.Weight), Enabled: row.Enabled != 0, UpdatedAt: row.UpdatedAt,
		})
	}
	return out, nil
}

func (r *Repository) SaveChannelKey(ctx context.Context, key ChannelKey) error {
	return r.store.InTx(ctx, func(tx db.Tx) error { return r.SaveChannelKeyTx(ctx, tx, key) })
}

func (r *Repository) SaveChannelKeyTx(ctx context.Context, tx db.Tx, key ChannelKey) error {
	if strings.TrimSpace(key.ID) == "" || strings.TrimSpace(key.ChannelID) == "" {
		return errors.New("routing: key id and channel_id are required")
	}
	if key.Weight <= 0 {
		key.Weight = 100
	}
	if key.UpdatedAt == 0 {
		key.UpdatedAt = time.Now().UTC().UnixMilli()
	}
	if tx.Dialect() == db.DialectPostgres {
		return r.pg.WithTx(tx.SQLTx()).UpsertChannelKey(ctx, pgstore.UpsertChannelKeyParams{
			ID: key.ID, ChannelID: key.ChannelID, Name: key.Name, ApiKey: key.APIKey,
			Weight: int32(key.Weight), Enabled: boolToInt32(key.Enabled), UpdatedAt: key.UpdatedAt,
		})
	}
	return r.sq.WithTx(tx.SQLTx()).UpsertChannelKey(ctx, sqlitestore.UpsertChannelKeyParams{
		ID: key.ID, ChannelID: key.ChannelID, Name: key.Name, ApiKey: key.APIKey,
		Weight: int64(key.Weight), Enabled: boolToInt64(key.Enabled), UpdatedAt: key.UpdatedAt,
	})
}

func (r *Repository) DeleteChannelKey(ctx context.Context, id string) error {
	return r.store.InTx(ctx, func(tx db.Tx) error { return r.DeleteChannelKeyTx(ctx, tx, id) })
}

func (r *Repository) DeleteChannelKeyTx(ctx context.Context, tx db.Tx, id string) error {
	if tx.Dialect() == db.DialectPostgres {
		return r.pg.WithTx(tx.SQLTx()).DeleteChannelKey(ctx, id)
	}
	return r.sq.WithTx(tx.SQLTx()).DeleteChannelKey(ctx, id)
}

func decodeChannelRow(id, name, format, baseURL, authHeader, groupID string, priority, weight int, enabled, proxyEnabled bool, modelsJSON, mappingJSON, headersJSON string, updatedAt int64) Channel {
	ch := Channel{
		ID:           id,
		Name:         name,
		Format:       protocol.Format(format),
		BaseURL:      baseURL,
		AuthHeader:   authHeader,
		GroupID:      groupID,
		Priority:     priority,
		Weight:       weight,
		Enabled:      enabled,
		ProxyEnabled: proxyEnabled,
		UpdatedAt:    updatedAt,
	}
	_ = json.Unmarshal([]byte(modelsJSON), &ch.Models)
	_ = json.Unmarshal([]byte(mappingJSON), &ch.ModelMapping)
	_ = json.Unmarshal([]byte(headersJSON), &ch.ExtraHeaders)
	return ch
}

func marshalJSONOrDefault(v any, fallback string) string {
	data, err := json.Marshal(v)
	if err != nil || string(data) == "null" {
		return fallback
	}
	return string(data)
}

func boolToInt32(b bool) int32 {
	if b {
		return 1
	}
	return 0
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
