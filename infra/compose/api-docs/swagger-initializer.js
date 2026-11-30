// Swagger UI for api/openapi/public.yaml, dev only (Compose profile "docs").
//
// The only server in public.yaml is http://go-api:8090, a Docker network name that the
// browser cannot resolve, and go-api allows no other origins (spec §7.1). So "Try it
// out" requests go to this origin under /go-api, and nginx passes them on to go-api.
// The contract is served as committed (ADR-005).
const specServer = "http://go-api:8090";

window.onload = function () {
  window.ui = SwaggerUIBundle({
    url: "/openapi/public.yaml",
    dom_id: "#swagger-ui",
    deepLinking: true,
    presets: [SwaggerUIBundle.presets.apis, SwaggerUIStandalonePreset],
    plugins: [SwaggerUIBundle.plugins.DownloadUrl],
    layout: "StandaloneLayout",
    // No requests to the public validator at validator.swagger.io.
    validatorUrl: null,
    requestInterceptor: (req) => {
      if (req.url === specServer || req.url.startsWith(specServer + "/")) {
        req.url = window.location.origin + "/go-api" + req.url.slice(specServer.length);
      }
      return req;
    },
  });
};
