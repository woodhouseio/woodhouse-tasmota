# Packages a pre-built static binary; the workflow (or `task image`) builds
# dist/linux-<arch>/woodhouse-tasmota first, so there is no Go toolchain here.
FROM scratch

ARG TARGETARCH
ARG CLIENT_MANIFEST
ARG VERSION=dev
ARG REVISION=unknown

LABEL io.woodhouse.client="${CLIENT_MANIFEST}" \
      org.opencontainers.image.source="https://github.com/woodhouseio/woodhouse-tasmota" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}"

COPY dist/linux-${TARGETARCH}/woodhouse-tasmota /woodhouse-tasmota
# scratch has no shell: copy an empty directory to create /data with the
# right owner. The store (a directory) lives here.
COPY --chown=65532:65532 dist/empty/ /data/

USER 65532:65532
ENTRYPOINT ["/woodhouse-tasmota"]
CMD ["--store", "/data"]
