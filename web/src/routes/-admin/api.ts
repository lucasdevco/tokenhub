const TOKEN_STORAGE_KEY = "tokenhub.admin.session";

export type AdminTab =
  | "channels"
  | "pricing"
  | "tokens"
  | "wallets"
  | "logs"
  | "audit";

export type ObsLogRow = {
  request_id: string;
  tenant_id: string;
  model: string;
  status_code: number;
  input_tokens: number;
  output_tokens: number;
  duration_ms: number;
  payload_state: string;
  archive_key?: string;
};

export type ObsLogDetail = ObsLogRow & {
  payload_source: string;
  archive_unavailable?: boolean;
  payload?: {
    request_body: string;
    response_body: string;
  };
};

export type ChannelRow = {
  id: string;
  name: string;
  format: string;
  base_url: string;
  enabled: boolean;
};

export type ChannelKeyRow = {
  id: string;
  channel_id: string;
  name: string;
  api_key: string;
  enabled: boolean;
};

export type PriceRow = {
  model: string;
  version: number;
  input_per_million: number;
  output_per_million: number;
};

export type TokenRow = {
  id: string;
  tenant_id: string;
  name: string;
  token_prefix: string;
  group_id: string;
  revoked_at: number;
};

export type WalletView = {
  tenant_id: string;
  balance_units: number;
  reserved_units: number;
};

export type AuditRow = {
  audit_id: string;
  occurred_at: number;
  actor_id: string;
  action: string;
  resource_type: string;
  resource_id: string;
  result: string;
};

export type AdminTabContext = {
  token: string;
  setError: (error: string) => void;
  setNotice: (notice: string) => void;
  reload: () => Promise<void>;
};

export function readAdminToken(): string {
  try {
    return window.sessionStorage.getItem(TOKEN_STORAGE_KEY) ?? "";
  } catch {
    return "";
  }
}

export function saveAdminToken(token: string) {
  try {
    window.sessionStorage.setItem(TOKEN_STORAGE_KEY, token);
  } catch {
    // Ignore browser storage errors.
  }
}

export function clearAdminToken() {
  try {
    window.sessionStorage.removeItem(TOKEN_STORAGE_KEY);
  } catch {
    // Ignore browser storage errors.
  }
}

export function adminFetch(
  path: string,
  token: string,
  init: { method?: string; body?: unknown } = {},
) {
  const headers: Record<string, string> = {
    Authorization: `Bearer ${token}`,
  };
  if (init.body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  return fetch(path, {
    method: init.method ?? (init.body === undefined ? "GET" : "POST"),
    headers,
    body: init.body === undefined ? undefined : JSON.stringify(init.body),
  });
}
