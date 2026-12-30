import type { ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import Sidebar, { type SettingsTab } from "@/components/sidebar";
import { cn } from "@/lib/utils";

type AppShellProps = {
  active?: SettingsTab | "logs" | "admin";
  settingsAvailable?: boolean;
  brandTo?: "/" | "/settings/providers";
  topbar?: ReactNode;
  shellClassName?: string;
  layoutClassName?: string;
  mainClassName?: string;
  children: ReactNode;
};

export function AppShell({
  active,
  settingsAvailable = true,
  brandTo = "/",
  topbar,
  shellClassName,
  layoutClassName,
  mainClassName,
  children,
}: AppShellProps) {
  return (
    <div className={cn("app-shell", shellClassName)}>
      <header className="topbar">
        <Link className="brand" to={brandTo}>
          TokenHub
        </Link>
        {topbar}
      </header>
      {active ? (
        <div className={cn("layout", layoutClassName)}>
          <Sidebar active={active} settingsAvailable={settingsAvailable} />
          <main className={mainClassName}>{children}</main>
        </div>
      ) : (
        <main className={mainClassName}>{children}</main>
      )}
    </div>
  );
}
