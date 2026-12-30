import { useEffect, useRef, useState } from "react";
import { get } from "./api";

export function useLiveEvents() {
  const [revision, setRevision] = useState(0);
  const [paused, setPausedState] = useState(false);
  const pausedRef = useRef(false);
  const [online, setOnline] = useState(false);
  const [configurable, setConfigurable] = useState(false);

  function setPaused(next: boolean | ((value: boolean) => boolean)) {
    const resolved =
      typeof next === "function" ? next(pausedRef.current) : next;
    pausedRef.current = resolved;
    setPausedState(resolved);
    if (!resolved) setRevision((value) => value + 1);
  }

  function refresh() {
    setRevision((value) => value + 1);
  }

  useEffect(() => {
    let active = true;
    const controller = new AbortController();
    get<{ settings: boolean }>("/api/capabilities", controller.signal)
      .then((value) => {
        if (active) setConfigurable(value.settings);
      })
      .catch(() => {});
    const events = new EventSource("/api/events");
    events.onopen = () => {
      if (active) {
        setOnline(true);
        if (!pausedRef.current) setRevision((value) => value + 1);
      }
    };
    events.onerror = () => {
      if (active) setOnline(false);
    };
    events.addEventListener("change", () => {
      if (active && !pausedRef.current) setRevision((value) => value + 1);
    });
    return () => {
      active = false;
      controller.abort();
      events.close();
    };
  }, []);

  return { online, configurable, paused, setPaused, revision, refresh };
}
