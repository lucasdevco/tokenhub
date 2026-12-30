import { useEffect, useState } from "react";
import { get, type FilePage, type RequestPage } from "./api";

export const PAGE = 100;

export function useLogsQuery(revision: number) {
  const [mode, setMode] = useState<"requests" | "files">("requests");
  const [query, setQuery] = useState("");
  const [search, setSearch] = useState("");
  const [filter, setFilter] = useState("");
  const [hours, setHours] = useState("1");
  const [cursors, setCursors] = useState([""]);
  const [page, setPage] = useState<RequestPage | FilePage>();
  const [error, setError] = useState("");
  const [loadedQuery, setLoadedQuery] = useState("");

  const offset = (cursors.length - 1) * PAGE;
  const cursor = cursors[cursors.length - 1];

  useEffect(() => {
    const timer = setTimeout(() => {
      setSearch(query);
      setCursors([""]);
    }, 200);
    return () => clearTimeout(timer);
  }, [query]);

  const queryKey = `${mode}:${cursor}:${search}:${filter}:${hours}:${revision}`;
  const loading = loadedQuery !== queryKey;

  useEffect(() => {
    const controller = new AbortController();
    const params = new URLSearchParams({
      offset: "0",
      cursor,
      limit: String(PAGE),
      q: search,
    });
    if (mode === "requests") {
      params.set("state", filter);
      params.set("hours", hours);
    }
    get<RequestPage | FilePage>(`/api/${mode}?${params}`, controller.signal)
      .then((result) => {
        if (controller.signal.aborted) return;
        setPage(result);
        setError(result.problem || "");
      })
      .catch((value) => {
        if (!controller.signal.aborted) setError(String(value));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoadedQuery(queryKey);
      });
    return () => controller.abort();
  }, [mode, cursor, search, filter, hours, revision, queryKey]);

  function changeMode(next: "requests" | "files") {
    setMode(next);
    setCursors([""]);
    setPage(undefined);
  }

  const requestPage =
    mode === "requests" ? (page as RequestPage | undefined) : undefined;
  const total = page?.total || 0;

  return {
    mode,
    query,
    setQuery,
    filter,
    setFilter,
    hours,
    setHours,
    setCursors,
    offset,
    page,
    requestPage,
    total,
    loading,
    error,
    changeMode,
  };
}
