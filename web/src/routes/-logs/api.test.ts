import { beforeEach as beforeEachLocale } from "vitest";
import { setLocale } from "@/lib/i18n";
beforeEachLocale(() => setLocale("zh-CN"));
import { expect, test } from "vitest";
import { callerLabel, relativeTime } from "./api";

test("relative request time handles unit boundaries, future times and invalid dates", () => {
  const now = Date.parse("2026-10-14T12:00:00Z");
  const at = (seconds: number) => new Date(now + seconds * 1000).toISOString();
  expect(relativeTime(at(-9), now)).toBe("刚刚");
  expect(relativeTime(at(-10), now)).toBe("10秒钟前");
  expect(relativeTime(at(-59), now)).toBe("59秒钟前");
  expect(relativeTime(at(-60), now)).toBe("1分钟前");
  expect(relativeTime(at(-3599), now)).toBe("59分钟前");
  expect(relativeTime(at(-3600), now)).toBe("1小时前");
  expect(relativeTime(at(-86400), now)).toBe("1天前");
  expect(relativeTime(at(60), now)).toBe("1分钟后");
  expect(relativeTime("invalid", now)).toBe("—");
});

test("identifies callers from the primary User-Agent product", () => {
  expect(
    callerLabel(
      "claude-cli/2.1.295 (external, claude-desktop-3p, agent-sdk/0.3.295)",
    ),
  ).toBe("Claude CLI");
  expect(
    callerLabel(
      "deepseek-harness/0.2.0-rc.2 (+https://github.com/deepseek-ai/deepseek-harness)",
    ),
  ).toBe("DeepSeek Harness");
  expect(callerLabel("curl/8.7.1")).toBe("curl");
  expect(callerLabel("custom-client")).toBe("custom-client");
  expect(callerLabel("  CLAUDE-CLI/2.1.295  ")).toBe("Claude CLI");
  expect(callerLabel("   ")).toBe("—");
  expect(callerLabel()).toBe("—");
});
