# syntax=docker/dockerfile:1
# Dev-only Swagger UI for api/openapi/public.yaml: Compose profile "docs" (README,
# "API docs"). The release workflow builds services/* only, so this image never ships.

# Static files only. The swagger-ui image's entrypoint rewrites swagger-initializer.js
# from environment variables, and those cannot set a requestInterceptor.
FROM swaggerapi/swagger-ui:v5.36.0 AS ui

FROM nginx:1.30.8-alpine
COPY --from=ui /usr/share/nginx/html/ /usr/share/nginx/html/
COPY swagger-initializer.js /usr/share/nginx/html/
COPY nginx.conf /etc/nginx/conf.d/default.conf
EXPOSE 8080
