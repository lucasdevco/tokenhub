package local

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// tomlDoc wraps a decoded TOML document map to keep lossless partial edits readable
// (preserving unknown user sections while mutating providers or active_provider).
type tomlDoc map[string]any

func decodeTOMLDoc(data []byte) (tomlDoc, error) {
	var doc map[string]any
	if _, err := toml.Decode(string(data), &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return tomlDoc(doc), nil
}

func (d tomlDoc) encode() ([]byte, error) {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(map[string]any(d)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (d tomlDoc) subMap(key, errMsg string) (tomlDoc, error) {
	raw, exists := d[key]
	if !exists || raw == nil {
		child := map[string]any{}
		d[key] = child
		return tomlDoc(child), nil
	}
	typed, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s", errMsg)
	}
	return tomlDoc(typed), nil
}

func configVersion(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func buildProviderCatalog(data []byte, status Status) (ProviderCatalog, error) {
	catalog := ProviderCatalog{
		Version:  configVersion(data),
		Status:   status,
		Services: []ProviderView{},
	}
	var cfg Config
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return catalog, err
	}
	catalog.Active = cfg.ActiveProvider
	for id, provider := range cfg.Providers {
		catalog.Services = append(catalog.Services, projectProviderView(id, provider, cfg.Logging.Enabled))
	}
	sort.Slice(catalog.Services, func(i, j int) bool {
		if catalog.Services[i].Name == catalog.Services[j].Name {
			return catalog.Services[i].ID < catalog.Services[j].ID
		}
		return catalog.Services[i].Name < catalog.Services[j].Name
	})
	return catalog, nil
}

func projectProviderView(id string, p Provider, defaultLogging bool) ProviderView {
	view := ProviderView{
		ID:           id,
		Name:         p.Name,
		Kind:         p.Kind,
		Address:      p.BaseURL,
		Accounts:     p.Accounts,
		Active:       p.ActiveAccount,
		Header:       "Authorization",
		Template:     "Bearer {}",
		Logging:      defaultLogging,
		ProxyEnabled: p.ProxyEnabled == nil || *p.ProxyEnabled,
	}
	if view.Name == "" {
		view.Name = id
	}
	if p.Logging != nil {
		view.Logging = *p.Logging
	}
	if auth := p.Authorization; auth != nil {
		if auth.Header != "" {
			view.Header = auth.Header
		}
		if auth.Template != "" {
			view.Template = auth.Template
		}
		if len(view.Accounts) == 0 && auth.BackendKey != "" {
			view.Accounts = []ProviderAccount{{ID: "default", Name: "Default", Key: auth.BackendKey}}
			view.Active = "default"
		}
	}
	if view.Accounts == nil {
		view.Accounts = []ProviderAccount{}
	}
	return view
}

func applyProviderChange(doc tomlDoc, catalog ProviderCatalog, change ProviderChange) error {
	providers, err := doc.subMap("providers", "invalid provider configuration format")
	if err != nil {
		return err
	}

	switch change.Action {
	case "save", "account":
		view, err := resolveProviderEdit(catalog, change)
		if err != nil {
			return err
		}
		node, err := providers.subMap(view.ID, "invalid provider configuration format")
		if err != nil {
			return err
		}
		if err := writeProvider(node, view); err != nil {
			return err
		}
		if change.Action == "save" && change.Activate {
			doc["active_provider"] = view.ID
		}
	case "select":
		if change.Provider != "" && findProviderView(catalog.Services, change.Provider) == nil {
			return fmt.Errorf("provider does not exist; reload and try again")
		}
		doc["active_provider"] = change.Provider
	case "delete":
		if findProviderView(catalog.Services, change.Provider) == nil {
			return fmt.Errorf("provider does not exist; reload and try again")
		}
		delete(providers, change.Provider)
		if catalog.Active == change.Provider {
			doc["active_provider"] = ""
		}
	default:
		return fmt.Errorf("unsupported provider action")
	}
	return nil
}

func resolveProviderEdit(catalog ProviderCatalog, change ProviderChange) (ProviderView, error) {
	view := change.Service
	if change.Action == "account" {
		existing := findProviderView(catalog.Services, change.Provider)
		if existing == nil {
			return ProviderView{}, fmt.Errorf("provider does not exist; reload and try again")
		}
		view = *existing
		view.Active = change.Account
		if change.Account == "" || !hasAccount(view.Accounts, change.Account) {
			return ProviderView{}, fmt.Errorf("account does not exist; reload and try again")
		}
	} else {
		if change.New && view.ID != strings.TrimSpace(view.ID) {
			return ProviderView{}, fmt.Errorf("provider ID must not have leading or trailing whitespace")
		}
		existing := findProviderView(catalog.Services, view.ID)
		if (change.New && existing != nil) || (!change.New && existing == nil) {
			return ProviderView{}, fmt.Errorf("provider was added or removed; reload and try again")
		}
	}

	view.Name = strings.TrimSpace(view.Name)
	if strings.TrimSpace(view.ID) == "" || view.Name == "" || strings.TrimSpace(view.Address) == "" {
		return ProviderView{}, fmt.Errorf("provider name and base URL are required")
	}
	for _, other := range catalog.Services {
		if other.ID != view.ID && other.Name == view.Name {
			return ProviderView{}, fmt.Errorf("provider name already exists")
		}
	}
	for i := range view.Accounts {
		view.Accounts[i].Name = strings.TrimSpace(view.Accounts[i].Name)
	}
	return view, nil
}

func writeProvider(node tomlDoc, view ProviderView) error {
	node["name"] = view.Name
	node["kind"] = view.Kind
	node["base_url"] = strings.TrimSpace(view.Address)
	node["logging"] = view.Logging
	node["proxy_enabled"] = view.ProxyEnabled
	node["accounts"] = mergeAccountEntries(node["accounts"], view.Accounts)
	node["active_account"] = view.Active

	auth, err := node.subMap("authorization", "invalid authorization configuration format")
	if err != nil {
		return err
	}
	delete(auth, "backend_key")
	if len(view.Accounts) > 0 || auth["client_key"] != nil {
		auth["header"] = view.Header
		auth["template"] = view.Template
	} else {
		delete(node, "authorization")
	}
	return nil
}

func mergeAccountEntries(existingRaw any, desired []ProviderAccount) []map[string]any {
	oldByID := map[string]map[string]any{}
	switch typed := existingRaw.(type) {
	case []map[string]any:
		for _, m := range typed {
			if id, _ := m["id"].(string); id != "" {
				oldByID[id] = m
			}
		}
	case []any:
		for _, item := range typed {
			if m, ok := item.(map[string]any); ok {
				if id, _ := m["id"].(string); id != "" {
					oldByID[id] = m
				}
			}
		}
	}

	out := make([]map[string]any, 0, len(desired))
	for _, acc := range desired {
		entry := map[string]any{}
		for k, v := range oldByID[acc.ID] {
			entry[k] = v
		}
		entry["id"] = acc.ID
		entry["name"] = acc.Name
		entry["key"] = acc.Key
		out = append(out, entry)
	}
	return out
}

func findProviderView(services []ProviderView, id string) *ProviderView {
	for i := range services {
		if services[i].ID == id {
			return &services[i]
		}
	}
	return nil
}

func hasAccount(accounts []ProviderAccount, id string) bool {
	for _, acc := range accounts {
		if acc.ID == id {
			return true
		}
	}
	return false
}
