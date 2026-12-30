import { createContext, useContext } from "react";
import type { Configuration } from "@/lib/config";
import type { Locale } from "@/lib/i18n";

export type Preferences = {
  locale?: Locale;
  auto_start: boolean;
  open_at_login: boolean;
};

export type SettingsLayoutValue = {
  cfg: Configuration | null;
  draft: string;
  setDraft: (draft: string) => void;
  tomlError: string;
  prefs?: Preferences;
  setPrefs: (preferences: Preferences) => void;
  filename: string;
  locked: boolean;
  loginSupported: boolean;
  finderSupported: boolean;
  edit: (path: (string | number)[], value: unknown) => void;
  setError: (error: string) => void;
  setNotice: (notice: string) => void;
  onOpenToml: () => void;
  perform: (action: () => Promise<void>) => Promise<void>;
};

export const SettingsLayoutContext = createContext<SettingsLayoutValue | null>(
  null,
);

export function useSettingsLayout() {
  const value = useContext(SettingsLayoutContext);
  if (!value)
    throw Error("useSettingsLayout must be used inside /settings layout");
  return value;
}
