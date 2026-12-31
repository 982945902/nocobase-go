# Use the directory containing package-default's Linux dist as the build context.
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian12:nonroot
FROM scratch AS directories
WORKDIR /app/storage
WORKDIR /app/backups

FROM ${RUNTIME_IMAGE}
WORKDIR /app
COPY --from=directories --chown=65532:65532 /app/ /app/
COPY --chown=65532:65532 dist/ /app/dist/
ENV NODE_ENV=production APP_BASE_PATH=/main APP_SERVER_HOST=0.0.0.0 APP_SERVER_PORT=13000
USER 65532:65532
EXPOSE 13000
HEALTHCHECK --interval=30s --timeout=5s --start-period=60s --retries=3 CMD ["/app/dist/nocobase", "--healthcheck"]
ENTRYPOINT ["/app/dist/nocobase"]
