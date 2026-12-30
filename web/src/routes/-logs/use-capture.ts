import { t, useLocale, type MessageKey } from "@/lib/i18n";
import { useEffect, useRef, useState } from "react";
import { CaptureDecoder, fromBase64, hex, pretty } from "./decoders";
import { bytes, get, type RawPage } from "./api";

type Message = { id: number; label: string; text: string };
type Preview = { headers: string; text: string; messages: Message[] };
type StatusMessage = {
  message: MessageKey;
  values: readonly (string | number)[];
};
export type View = "stream" | "raw" | "hex";
const LIMIT = 2 * 1024 * 1024;
const EMPTY_PREVIEW: Preview = { headers: "", text: "", messages: [] };

export function useCapture(
  name: string | undefined,
  view: View,
  following: boolean,
  rawOffset: number,
  revision: number,
  selection: number,
) {
  useLocale();
  const sessionKey = `${name ?? ""}:${selection}`;
  const streamKey = `${sessionKey}:${view}:${following}`;
  const rawKey = `${sessionKey}:${view}:${rawOffset}`;

  const [previewState, setPreviewState] = useState<{
    key: string;
    value: Preview;
  }>({ key: "", value: EMPTY_PREVIEW });
  const [rawState, setRawState] = useState<{
    key: string;
    value: { text: string; page: RawPage } | null;
  }>({ key: "", value: null });
  const [streamProgress, setStreamProgress] = useState<{
    key: string;
    offset: number;
    ended: boolean;
  }>({ key: "", offset: 0, ended: false });
  const [streamStatusState, setStreamStatusState] = useState<{
    key: string;
    value: StatusMessage;
  } | null>(null);
  const [rawStatusState, setRawStatusState] = useState<{
    key: string;
    value: StatusMessage;
  } | null>(null);
  const [streamErrorState, setStreamErrorState] = useState<{
    key: string;
    value: string;
  }>({ key: "", value: "" });
  const [rawErrorState, setRawErrorState] = useState<{
    key: string;
    value: string;
  }>({ key: "", value: "" });

  const current = useRef({
    offset: 0,
    preview: { headers: "", text: "", messages: [] } as Preview,
    decoder: null as CaptureDecoder | null,
    ended: false,
    id: 0,
  });
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);

  useEffect(() => {
    if (timer.current) clearTimeout(timer.current);
    timer.current = undefined;
    const data = {
      offset: 0,
      preview: { headers: "", text: "", messages: [] } as Preview,
      decoder: null as CaptureDecoder | null,
      ended: false,
      id: 0,
    };
    current.current = data;
    const schedule = () => {
      if (timer.current) return;
      timer.current = setTimeout(() => {
        timer.current = undefined;
        if (current.current === data)
          setPreviewState({
            key: sessionKey,
            value: {
              ...data.preview,
              messages: [...data.preview.messages],
            },
          });
      }, 80);
    };
    const text = (value: string) => {
      data.preview.text = (data.preview.text + value).slice(-LIMIT);
      schedule();
    };
    data.decoder = new CaptureDecoder(
      (label, value) => {
        const message = {
          id: ++data.id,
          label,
          text: pretty(value).slice(0, LIMIT),
        };
        const messages = data.preview.messages;
        messages.push(message);
        let size = messages.reduce((sum, item) => sum + item.text.length, 0);
        while (messages.length > 300 || size > LIMIT) {
          size -= messages.shift()!.text.length;
        }
        schedule();
      },
      (headers) => {
        data.preview.headers = headers;
        schedule();
      },
      text,
    );
    return () => {
      if (timer.current) clearTimeout(timer.current);
      timer.current = undefined;
    };
  }, [name, selection, sessionKey]);

  useEffect(() => {
    if (!name || view !== "stream") return;
    const data = current.current;
    if (data.ended || !following) return;
    let active = true;
    const stream = new EventSource(
      `/api/tail?name=${encodeURIComponent(name)}&offset=${data.offset}`,
    );
    stream.onopen = () => {
      if (active)
        setStreamStatusState({
          key: streamKey,
          value: {
            message: "Live preview · {0}",
            values: [bytes(data.offset)],
          },
        });
    };
    stream.addEventListener("chunk", (event) => {
      if (!active) return;
      try {
        const chunk = JSON.parse(event.data);
        if (chunk.offset !== data.offset)
          throw Error(
            t("Stream offset mismatch. Select the request again to replay it."),
          );
        data.decoder!.push(fromBase64(chunk.data));
        data.offset = chunk.next;
        setStreamProgress({
          key: sessionKey,
          offset: data.offset,
          ended: false,
        });
        setStreamStatusState({
          key: streamKey,
          value: {
            message: "Live preview · {0}",
            values: [bytes(data.offset)],
          },
        });
      } catch (value) {
        setStreamErrorState({ key: streamKey, value: String(value) });
        stream.close();
      }
    });
    stream.addEventListener("end", () => {
      if (!active) return;
      data.decoder!.end();
      data.ended = true;
      setStreamProgress({
        key: sessionKey,
        offset: data.offset,
        ended: true,
      });
      setStreamStatusState({
        key: streamKey,
        value: {
          message: "Completed · {0}",
          values: [bytes(data.offset)],
        },
      });
      stream.close();
    });
    stream.addEventListener("waiting", () => {
      if (active)
        setStreamStatusState({
          key: streamKey,
          value: {
            message: "Waiting for more data · {0}",
            values: [bytes(data.offset)],
          },
        });
    });
    stream.addEventListener("failure", () => {
      if (active) {
        setStreamErrorState({
          key: streamKey,
          value: t(
            "Could not read the capture file. Select it again or download the original.",
          ),
        });
        stream.close();
      }
    });
    stream.onerror = () => {
      if (active)
        setStreamStatusState({
          key: streamKey,
          value: {
            message: "Reconnecting · Received data retained",
            values: [],
          },
        });
    };
    return () => {
      active = false;
      stream.close();
    };
  }, [name, view, following, selection, sessionKey, streamKey]);

  useEffect(() => {
    if (!name || view === "stream") return;
    const controller = new AbortController();
    async function loadRaw() {
      if (view === "raw") {
        const response = await fetch(
          `/api/file?name=${encodeURIComponent(name!)}&download=1`,
          { signal: controller.signal },
        );
        if (!response.ok) throw Error(await response.text());
        const data = await response.arrayBuffer();
        if (controller.signal.aborted) return;
        setRawErrorState({ key: rawKey, value: "" });
        setRawState({
          key: rawKey,
          value: {
            text: new TextDecoder().decode(data),
            page: {
              data: "",
              offset: 0,
              next: data.byteLength,
              size: data.byteLength,
            },
          },
        });
        setRawStatusState({
          key: rawKey,
          value: {
            message: "Full raw file · {0}",
            values: [bytes(data.byteLength)],
          },
        });
        return;
      }
      const page = await get<RawPage>(
        `/api/file?name=${encodeURIComponent(name!)}&offset=${rawOffset}`,
        controller.signal,
      );
      if (controller.signal.aborted) return;
      const data = fromBase64(page.data);
      const text = Array.from(
        { length: Math.ceil(data.length / 16) },
        (_, index) =>
          `${(page.offset + index * 16).toString(16).padStart(8, "0")}  ${hex(data.subarray(index * 16, index * 16 + 16))}`,
      ).join("\n");
      setRawErrorState({ key: rawKey, value: "" });
      setRawState({ key: rawKey, value: { text, page } });
      setRawStatusState({
        key: rawKey,
        value: { message: "Raw file · 64 KiB pages", values: [] },
      });
    }
    loadRaw().catch((value) => {
      if (!controller.signal.aborted)
        setRawErrorState({ key: rawKey, value: String(value) });
    });
    return () => controller.abort();
  }, [name, view, rawOffset, revision, selection, rawKey]);

  const progress =
    streamProgress.key === sessionKey
      ? streamProgress
      : { offset: 0, ended: false };
  const preview =
    previewState.key === sessionKey ? previewState.value : EMPTY_PREVIEW;
  const raw = rawState.key === rawKey ? rawState.value : null;

  let status: StatusMessage;
  if (!name) {
    status = { message: "Waiting for capture file", values: [] };
  } else if (view === "stream") {
    if (progress.ended) {
      status = { message: "Completed · {0}", values: [bytes(progress.offset)] };
    } else if (!following) {
      status = {
        message: "Preview paused · {0} · Capture to disk continues",
        values: [bytes(progress.offset)],
      };
    } else if (streamStatusState?.key === streamKey) {
      status = streamStatusState.value;
    } else {
      status = { message: "Connecting to stream", values: [] };
    }
  } else if (rawStatusState?.key === rawKey) {
    status = rawStatusState.value;
  } else {
    status = { message: "Reading raw data", values: [] };
  }

  const error =
    view === "stream"
      ? streamErrorState.key === streamKey
        ? streamErrorState.value
        : ""
      : rawErrorState.key === rawKey
        ? rawErrorState.value
        : "";

  return { preview, raw, status: t(status.message, status.values), error };
}
