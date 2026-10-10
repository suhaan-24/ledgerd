// Kept in its own file (not an inline <script>) so the page works under a
// strict Content-Security-Policy that forbids inline scripts.
window.ui = SwaggerUIBundle({
  url: "/docs/openapi.yaml",
  dom_id: "#swagger-ui",
  deepLinking: true,
  // Keep the bearer token across page reloads after clicking "Authorize".
  persistAuthorization: true,
  // Show request duration next to each response.
  displayRequestDuration: true,
  tryItOutEnabled: true,
});
