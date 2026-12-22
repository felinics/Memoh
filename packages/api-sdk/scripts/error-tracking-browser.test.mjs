import assert from "node:assert/strict";
import test from "node:test";
import { getReplay } from "@sentry/browser";
import {
  createLazyErrorTracker,
} from "../node_modules/.cache/api-sdk-test/index.js";
import { initErrorTracker } from "../node_modules/.cache/api-sdk-test/error-tracking.js";
import * as errorTrackingReplaySubpath from "../node_modules/.cache/api-sdk-test/error-tracking-replay.js";

const TEST_DSN = "https://publickey@sentry.example.invalid/42";
const TEST_JWT = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0";

test("live browser history.pushState instrumentation scrubs fragment secrets, bare query tokens, and unsafe query keys across error breadcrumbs and Replay", async () => {
  const savedDescriptors = new Map();
  const globalKeys = [
    "window",
    "addEventListener",
    "removeEventListener",
    "document",
    "location",
    "history",
    "MutationObserver",
    "Node",
    "Element",
    "HTMLElement",
    "HTMLFormElement",
    "HTMLInputElement",
    "HTMLTextAreaElement",
    "HTMLSelectElement",
    "HTMLOptionElement",
    "CSSStyleDeclaration",
    "CSSStyleSheet",
    "sessionStorage",
  ];
  for (const key of globalKeys) {
    savedDescriptors.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  }
  const savedProcessType = Object.getOwnPropertyDescriptor(process, "type");

  const storage = new Map();
  const mockLocation = {
    href: "https://app.example.test/settings?tab=security&token=initsecret#raw_init_frag_111",
    origin: "https://app.example.test",
    pathname: "/settings",
    search: "?tab=security&token=initsecret",
    hash: "#raw_init_frag_111",
  };
  class MockNode {
    static ELEMENT_NODE = 1;
    static TEXT_NODE = 3;
    static DOCUMENT_NODE = 9;
    static DOCUMENT_TYPE_NODE = 10;
    ELEMENT_NODE = 1;
    TEXT_NODE = 3;
    DOCUMENT_NODE = 9;
    DOCUMENT_TYPE_NODE = 10;
    contains() {
      return false;
    }
  }
  class MockElement extends MockNode {
    attachShadow() {
      return null;
    }
  }
  const mockDocEl = Object.assign(new MockElement(), {
    nodeType: 1,
    tagName: "HTML",
    nodeName: "HTML",
    childNodes: [],
    attributes: [],
    getAttribute: () => null,
    hasAttribute: () => false,
    matches: () => false,
  });
  const mockDocument = Object.assign(new MockNode(), {
    nodeType: 9,
    documentElement: mockDocEl,
    childNodes: [mockDocEl],
    head: Object.assign(new MockElement(), {
      nodeType: 1,
      tagName: "HEAD",
      nodeName: "HEAD",
      childNodes: [],
      attributes: [],
    }),
    body: Object.assign(new MockElement(), {
      nodeType: 1,
      tagName: "BODY",
      nodeName: "BODY",
      childNodes: [],
      attributes: [],
    }),
    location: mockLocation,
    visibilityState: "visible",
    compatMode: "CSS1Compat",
    referrer: "",
    defaultView: globalThis,
    readyState: "complete",
    styleSheets: [],
    getSelection: () => null,
    addEventListener: () => {},
    removeEventListener: () => {},
    querySelector: () => null,
    querySelectorAll: () => [],
    getElementsByTagName: () => [],
    createElement: () => ({ setAttribute() {}, style: {} }),
  });
  mockDocEl.ownerDocument = mockDocument;
  const mockHistory = {
    pushState(_state, _title, url) {
      const next = new URL(String(url), mockLocation.origin);
      mockLocation.href = next.href;
      mockLocation.pathname = next.pathname;
      mockLocation.search = next.search;
      mockLocation.hash = next.hash;
    },
    replaceState() {},
  };

  // Install browser globals BEFORE the first Sentry init() in this process so
  // breadcrumbsIntegration({ history: true }) genuinely instruments history.pushState.
  for (const [key, value] of Object.entries({
    window: globalThis,
    addEventListener: () => {},
    removeEventListener: () => {},
    document: mockDocument,
    location: mockLocation,
    history: mockHistory,
    MutationObserver: class {
      observe() {}
      disconnect() {}
      takeRecords() {
        return [];
      }
    },
    Node: MockNode,
    Element: MockElement,
    HTMLElement: class extends MockElement {},
    HTMLFormElement: class extends MockElement {},
    HTMLInputElement: class extends MockElement {},
    HTMLTextAreaElement: class extends MockElement {},
    HTMLSelectElement: class extends MockElement {},
    HTMLOptionElement: class extends MockElement {},
    CSSStyleDeclaration: class {
      setProperty() {}
      removeProperty() {
        return "";
      }
    },
    CSSStyleSheet: class {
      insertRule() {
        return 0;
      }
      deleteRule() {}
      replace() {
        return Promise.resolve(this);
      }
      replaceSync() {}
    },
    sessionStorage: {
      getItem: (k) => storage.get(k) ?? null,
      setItem: (k, v) => storage.set(k, String(v)),
      removeItem: (k) => storage.delete(k),
    },
  })) {
    Object.defineProperty(globalThis, key, { configurable: true, value });
  }
  Object.defineProperty(process, "type", { configurable: true, value: "renderer" });

  const errorEvents = [];
  const replayEvents = [];
  const replayRecordings = [];
  const transport = {
    async send(envelope) {
      for (const [itemHeader, payload] of envelope[1]) {
        if (itemHeader?.type === "event") {
          errorEvents.push(payload);
        } else if (itemHeader?.type === "replay_event") {
          replayEvents.push(payload);
        } else if (itemHeader?.type === "replay_recording") {
          replayRecordings.push(
            typeof payload === "string" ? payload : new TextDecoder().decode(payload),
          );
        }
      }
      return { statusCode: 200 };
    },
    async flush() {
      return true;
    },
  };

  let controller;
  try {
    controller = createLazyErrorTracker(
      async () => ({ initErrorTracker }),
      {
        app: "web",
        transport,
        pathRedactors: [/(?<=\bmc_ecc_)[^\s"'<>]+/g],
        loadReplay: async () => errorTrackingReplaySubpath,
      },
    );
    await controller.init({
      edition: "oss",
      errorTracking: {
        dsn: TEST_DSN,
        environment: "prod",
        sampleRate: 1.0,
        replaySessionSampleRate: 0,
        replayOnErrorSampleRate: 1.0,
      },
    });

    const replay = getReplay();
    assert.ok(replay, "expected Replay integration to activate");

    // Push live navigations with fragment PII, bare arbitrary fragments, safe hash routes,
    // and bare query PII.
    globalThis.history.pushState(
      {},
      "",
      `/cb#tab=alice@example.com&status=${TEST_JWT}`,
    );
    globalThis.history.pushState(
      {},
      "",
      "/settings?tab=security#raw_secret_fragment_999",
    );
    globalThis.history.pushState(
      {},
      "",
      "/#settings/account?tab=security&token=navsecret",
    );
    globalThis.history.pushState(
      {},
      "",
      "/settings/email-change#mc_ecc_cancel_secret_888",
    );
    globalThis.history.pushState(
      {},
      "",
      "/page?alice@example.com&tab=overview&window=7d",
    );

    if (replay["_replay"]?.session) {
      replay["_replay"].session.started = Date.now() - 10_000;
    }

    controller.tracker.captureException(new Error("live history privacy check"));
    await new Promise((resolve) => setTimeout(resolve, 100));
    await controller.tracker.flush(1000);

    assert.equal(errorEvents.length, 1, "expected 1 error event");
    const errEvent = errorEvents[0];
    const navBreadcrumbs = (errEvent.breadcrumbs ?? []).filter((b) => b.category === "navigation");
    assert.ok(
      navBreadcrumbs.length >= 5,
      `expected live history.pushState to emit >= 5 navigation breadcrumbs, got ${navBreadcrumbs.length}`,
    );

    const navDestinations = navBreadcrumbs.map((b) => b.data?.to);
    assert.deepEqual(navDestinations, [
      "/cb#tab=[REDACTED]&status=[REDACTED]",
      "/settings?tab=security",
      "/#settings/account?tab=security&token=[REDACTED]",
      "/settings/email-change#mc_ecc_[REDACTED]",
      "/page?[REDACTED]=[REDACTED]&tab=overview&window=7d",
    ]);
    assert.equal(
      errEvent.request?.url,
      "https://app.example.test/page?[REDACTED]=[REDACTED]&tab=overview&window=7d",
    );

    assert.ok(replayEvents.length >= 1, "expected replay_event payload");
    assert.ok(replayRecordings.length >= 1, "expected replay_recording payload");

    const serializedError = JSON.stringify(errorEvents);
    const serializedReplay = JSON.stringify(replayEvents);
    const serializedRecording = replayRecordings.join("\n");
    for (const leaked of [
      "initsecret",
      "raw_init_frag_111",
      "alice@example.com",
      TEST_JWT,
      "raw_secret_fragment_999",
      "navsecret",
      "cancel_secret_888",
    ]) {
      assert.ok(!serializedError.includes(leaked), `secret leaked in error event: ${leaked}`);
      assert.ok(!serializedReplay.includes(leaked), `secret leaked in replay_event: ${leaked}`);
      assert.ok(!serializedRecording.includes(leaked), `secret leaked in replay_recording: ${leaked}`);
    }
  } finally {
    await controller?.tracker.close(0);
    controller?.teardown();
    for (const [key, desc] of savedDescriptors.entries()) {
      if (desc) {
        Object.defineProperty(globalThis, key, desc);
      } else {
        delete globalThis[key];
      }
    }
    if (savedProcessType) {
      Object.defineProperty(process, "type", savedProcessType);
    } else {
      delete process.type;
    }
  }
});
