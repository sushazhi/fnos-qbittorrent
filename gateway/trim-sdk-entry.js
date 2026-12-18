// Bundled at build time from the pinned @trimjs/web-app package.
import { TrimApp } from "@trimjs/web-app";
(function () {
  "use strict";
  if (typeof window === "undefined" || window.self !== window.top) return;
  try {
    var app = new TrimApp();
    window.__qbTrimApp = app;
    window.__qbTrimSDKReady = Promise.resolve(
      typeof app.ready === "function" ? app.ready() : undefined
    ).catch(function (err) {
      if (window.console && console.warn) console.warn("[qb-pick] fnOS SDK initialization failed", err);
    });
  } catch (err) {
    if (window.console && console.warn) console.warn("[qb-pick] fnOS SDK unavailable", err);
  }
})();
