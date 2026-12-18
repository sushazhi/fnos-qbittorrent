// Loads the official fnOS Web App SDK at runtime from npm's latest tag.
// This keeps the SDK out of the gateway binary and FPK.
(function () {
  "use strict";
  if (typeof window === "undefined") return;
  window.__qbTrimSDKReady = import("https://esm.sh/@trimjs/web-app@latest?bundle")
    .then(function (sdk) {
      if (typeof sdk.TrimApp !== "function") throw new Error("CDN module does not export TrimApp");
      var app = new sdk.TrimApp();
      window.__qbTrimApp = app;
      return Promise.resolve(typeof app.ready === "function" ? app.ready() : undefined)
        .then(function () { return app; });
    })
    .catch(function (err) {
      window.__qbTrimSDKError = err;
      if (window.console && console.warn) console.warn("[qb-pick] fnOS SDK CDN load/initialization failed", err);
      return null;
    });
})();
