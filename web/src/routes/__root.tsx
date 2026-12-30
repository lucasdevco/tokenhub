import { createRootRoute, Outlet } from "@tanstack/react-router";
import { t, useLocale } from "@/lib/i18n";

function NotFound() {
  useLocale();
  return <p>{t("Page not found.")}</p>;
}

export const Route = createRootRoute({
  component: Outlet,
  validateSearch: (search: Record<string, unknown>) => search,
  notFoundComponent: NotFound,
});
