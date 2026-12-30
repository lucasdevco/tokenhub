import { useEffect, useState } from "react";
import { useLocation, useNavigate } from "@tanstack/react-router";
import { get, type CaptureFile, type Transaction } from "./api";

export function useRequestDetail(revision: number) {
  const navigate = useNavigate();
  const requestKey = useLocation({
    select: (location) =>
      typeof location.search.request === "string"
        ? location.search.request
        : undefined,
  });

  function setRequestKey(request: string | undefined) {
    void navigate({
      to: ".",
      search: (previous) => {
        const next = { ...previous };
        if (request) next.request = request;
        else delete next.request;
        return next;
      },
      hash: (previous) => previous ?? "",
      replace: true,
    });
  }

  const [detail, setDetail] = useState<Transaction>();
  const [detailError, setDetailError] = useState("");
  const [loadedDetailKey, setLoadedDetailKey] = useState("");
  const [file, setFile] = useState<CaptureFile>();
  const [selection, setSelection] = useState(0);

  const detailKey = requestKey ? `${requestKey}:${revision}:${selection}` : "";
  const detailLoading = !!requestKey && loadedDetailKey !== detailKey;

  useEffect(() => {
    if (!requestKey) return;
    const controller = new AbortController();
    get<Transaction>(
      `/api/requests/${encodeURIComponent(requestKey)}`,
      controller.signal,
    )
      .then((result) => {
        if (!controller.signal.aborted) {
          setDetail(result);
          setDetailError("");
        }
      })
      .catch((value) => {
        if (!controller.signal.aborted) setDetailError(String(value));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoadedDetailKey(detailKey);
      });
    return () => controller.abort();
  }, [requestKey, detailKey]);

  function selectRequest(item: Transaction) {
    setSelection((value) => value + 1);
    setDetailError("");
    setFile(undefined);
    setRequestKey(item.key);
    setDetail(item);
  }

  function selectFile(item: CaptureFile) {
    setRequestKey(undefined);
    setDetail(undefined);
    setFile(item);
    setSelection((value) => value + 1);
    setDetailError("");
  }

  function closeDrawer() {
    setRequestKey(undefined);
    setFile(undefined);
    setDetail(undefined);
    setDetailError("");
  }

  return {
    requestKey,
    detail: requestKey ? detail : undefined,
    detailLoading,
    detailError: requestKey ? detailError : "",
    file,
    selection,
    selectRequest,
    selectFile,
    closeDrawer,
  };
}
