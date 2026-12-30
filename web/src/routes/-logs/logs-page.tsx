import { useEffect } from "react";
import { getLocale, t, useLocale } from "@/lib/i18n";
import ServiceToolbar from "@/components/service-toolbar";
import { AppShell } from "@/components/app-shell";
import { SegmentedControl } from "@/components/ui/segmented-control";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { NativeSelect } from "@/components/ui/native-select";
import { Alert, AlertDescription } from "@/components/ui/alert";
import type { FilePage, RequestPage } from "./api";
import CaptureDrawer from "./capture-drawer";
import RequestChart from "./request-chart";
import { FilesTable, RequestsTable } from "./logs-tables";
import { useLiveEvents } from "./use-live-events";
import { useLogsQuery } from "./use-logs-query";
import { useRequestDetail } from "./use-request-detail";
import "./logs.css";

export default function Logs() {
  const locale = useLocale();
  useEffect(() => {
    document.title = t("Request logs · TokenHub");
  }, [locale]);

  const events = useLiveEvents();
  const logs = useLogsQuery(events.revision);
  const drawer = useRequestDetail(events.revision);

  function handleModeChange(next: "requests" | "files") {
    logs.changeMode(next);
    drawer.closeDrawer();
  }

  return (
    <AppShell
      active="logs"
      settingsAvailable={events.configurable}
      shellClassName="logs-app"
      layoutClassName="logs-layout"
      mainClassName="logs-main"
      topbar={
        <>
          <span className={`status ${events.online ? "running" : "stopped"}`}>
            <i />
            {events.paused
              ? t("List paused")
              : events.online
                ? t("Live updates")
                : t("Reconnecting")}
          </span>
          <ServiceToolbar />
        </>
      }
    >
      <div className="logs-heading">
        <div>
          <h1>{t("Request logs")}</h1>
        </div>
        {logs.requestPage && (
          <div className="capture-counts">
            <span>
              {logs.requestPage.all.toLocaleString(getLocale())} {t("records")}
            </span>
            <span>
              {logs.requestPage.unfinished.toLocaleString(getLocale())}{" "}
              {t("unfinished")}
            </span>
            <span>
              {logs.requestPage.errors.toLocaleString(getLocale())}{" "}
              {t("errors")}
            </span>
          </div>
        )}
      </div>
      {logs.error && (
        <Alert variant="destructive" className="message error" role="alert">
          <AlertDescription>{logs.error}</AlertDescription>
        </Alert>
      )}
      {logs.mode === "requests" && (
        <RequestChart
          histogram={logs.requestPage?.histogram}
          hours={logs.hours}
          onHoursChange={logs.setHours}
          loading={logs.loading}
          error={!!logs.error}
        />
      )}
      <div className="logs-workspace">
        <section className="capture-library" aria-label={t("Capture records")}>
          <div className="logs-toolbar">
            <SegmentedControl
              aria-label={t("Record type")}
              value={logs.mode}
              options={[
                { value: "requests", label: t("Request") },
                { value: "files", label: t("File") },
              ]}
              onValueChange={(value) =>
                handleModeChange(value as "requests" | "files")
              }
            />
            <Button variant="outline" size="sm" onClick={events.refresh}>
              {t("Refresh")}
            </Button>
            <Button
              variant="outline"
              size="sm"
              onClick={() => events.setPaused((value) => !value)}
            >
              {events.paused ? t("Resume updates") : t("Pause updates")}
            </Button>
            <Input
              className="logs-search"
              type="search"
              aria-label={t("Search captures")}
              placeholder={
                logs.mode === "requests"
                  ? t("Search URL, ID, method, status…")
                  : t("Search file name or archive…")
              }
              value={logs.query}
              onChange={(event) => logs.setQuery(event.target.value)}
            />
            <NativeSelect
              aria-label={t("Capture status")}
              value={logs.filter}
              disabled={logs.mode === "files"}
              onChange={(event) => {
                logs.setFilter(event.target.value);
                logs.setCursors([""]);
              }}
            >
              <option value="">{t("All statuses")}</option>
              <option value="unfinished">{t("unfinished")}</option>
              <option value="completed">{t("Completed")}</option>
              <option value="error">{t("Request error")}</option>
              <option value="capture_error">{t("Capture error")}</option>
            </NativeSelect>
          </div>
          <div className="capture-table" aria-busy={logs.loading}>
            {logs.mode === "requests" ? (
              <RequestsTable
                items={(logs.page as RequestPage | undefined)?.items || []}
                selectedKey={drawer.requestKey}
                onSelect={drawer.selectRequest}
              />
            ) : (
              <FilesTable
                items={(logs.page as FilePage | undefined)?.items || []}
                selectedFileName={drawer.file?.name}
                onSelect={drawer.selectFile}
              />
            )}
            {!logs.total && (
              <div className="logs-empty">
                {logs.loading
                  ? t("Loading records…")
                  : t("No matching capture records.")}
              </div>
            )}
          </div>
          <div className="logs-pagination">
            <span>
              {logs.page?.items.length
                ? `${logs.offset + 1}–${logs.offset + logs.page.items.length} / ${logs.total.toLocaleString(getLocale())}`
                : t("0 records")}
            </span>
            <div>
              <Button
                variant="outline"
                size="sm"
                disabled={logs.offset === 0 || logs.loading}
                onClick={() => logs.setCursors((value) => value.slice(0, -1))}
              >
                {t("Previous")}
              </Button>
              <Button
                variant="outline"
                size="sm"
                disabled={!logs.page?.next_cursor || logs.loading}
                onClick={() => {
                  if (logs.page?.next_cursor)
                    logs.setCursors((value) => [
                      ...value,
                      logs.page!.next_cursor!,
                    ]);
                }}
              >
                {t("Next")}
              </Button>
            </div>
          </div>
          {logs.page?.indexing && (
            <p className="logs-footnote" role="status">
              {t(
                "Building the history index in the background. Showing indexed records.",
              )}
            </p>
          )}
          <p className="logs-footnote">
            {t(
              "Read-only view. Unfinished records may be active requests or interrupted captures.",
            )}
          </p>
        </section>
      </div>
      <CaptureDrawer
        requestKey={drawer.requestKey}
        detail={drawer.detail}
        file={drawer.file}
        detailLoading={drawer.detailLoading}
        detailError={drawer.detailError}
        revision={events.revision}
        selection={drawer.selection}
        onClose={drawer.closeDrawer}
      />
    </AppShell>
  );
}
