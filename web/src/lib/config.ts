import { parse, stringify } from "smol-toml";

export type Provider = {
  name?: string;
  kind?: string;
  accounts?: { id: string; name: string; key: string }[];
  active_account?: string;
  base_url?: string;
  logging?: boolean;
  proxy_enabled?: boolean;
  authorization?: {
    header?: string;
    template?: string;
    backend_key?: string;
    client_key?: string;
  };
};

// Form fields are typed; the TOML document still preserves unknown fields.
export type Configuration = {
  server?: { host?: string; port?: number };
  logging?: {
    enabled?: boolean;
    log_dir?: string;
    console?: boolean;
    retention_days?: number;
  };
  http_client?: { proxy_url?: string; proxy_from_environment?: boolean };
  providers?: Record<string, Provider>;
  active_provider?: string;
  [key: string]: unknown;
};

export function readDraft(text: string) {
  let config: Configuration | null = null;
  let error = "";
  try {
    config = parse(text) as Configuration;
  } catch (value) {
    error = value instanceof Error ? value.message : String(value);
  }
  return { config, error };
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return !!value && typeof value === "object" && !Array.isArray(value);
}

export function editDraft(
  text: string,
  path: (string | number)[],
  value: unknown,
): string {
  const root = parse(text) as Record<string, unknown>;
  if (path.length === 0) return stringify(root);

  let cursor: Record<string, unknown> = root;
  for (let i = 0; i < path.length - 1; i++) {
    const key = String(path[i]);
    const next = cursor[key];
    if (!isPlainObject(next)) {
      if (value === undefined) return stringify(root);
      const created: Record<string, unknown> = {};
      cursor[key] = created;
      cursor = created;
    } else {
      cursor = next;
    }
  }

  const leaf = String(path[path.length - 1]);
  if (value === undefined) {
    delete cursor[leaf];
  } else {
    cursor[leaf] = value;
  }
  return stringify(root);
}

export function updateCredential(
  text: string,
  provider: string,
  key: string,
  value: string,
) {
  const root = parse(text) as Record<string, unknown>;
  const providers = isPlainObject(root.providers)
    ? root.providers
    : ((root.providers = {}), root.providers as Record<string, unknown>);
  const target = isPlainObject(providers[provider])
    ? (providers[provider] as Record<string, unknown>)
    : ((providers[provider] = {}),
      providers[provider] as Record<string, unknown>);
  const auth = isPlainObject(target.authorization)
    ? (target.authorization as Record<string, unknown>)
    : ((target.authorization = {}),
      target.authorization as Record<string, unknown>);

  if (value === "") delete auth[key];
  else auth[key] = value;

  if (!auth.backend_key && !auth.client_key) {
    delete target.authorization;
  }
  return stringify(root);
}
