# nogt hub, hub-only (no terminals of its own): every machine joins it by dialing out.
# The image also carries builds for every platform, served on /download and used for remote
# updates; its own binary is one of them. A release puts its own files in (the "builds" stage is
# replaced with --build-context builds=build/dist), so the image serves exactly that release.
#
#   docker build --build-arg VERSION=0.1.0 -t nogt .
#   docker compose up -d && docker compose exec nogt /nogt url     # how to log in (the token for your proxy's address)
#
# Without that, the builds are made here: once, natively (BUILDPLATFORM), whichever platforms
# the image is for, so with no emulation and no second copy of the same work per platform.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS base
RUN mkdir -p /out/data && chown 65532:65532 /out/data

FROM base AS compile
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN sh scripts/dist.sh "$VERSION" /out/dist

# The builds, at the top of their own stage: what --build-context builds=<folder> replaces.
FROM scratch AS builds
COPY --from=compile /out/dist/ /

FROM scratch
ARG TARGETARCH
ARG VERSION=dev
LABEL org.opencontainers.image.source="https://github.com/ncuria/nogt" \
      org.opencontainers.image.description="nogt hub: watch and nudge Claude Code sessions across your machines" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="$VERSION"
COPY --from=base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builds /nogt-linux-${TARGETARCH} /nogt
COPY --from=builds / /dist
COPY --from=base --chown=65532:65532 /out/data /data
COPY LICENSE THIRD_PARTY_NOTICES.md /
# HOME holds ~/.nogt (web token, join tokens, the hub's TLS key, push devices): keep /data on a volume.
ENV HOME=/data NOGT_DIST=/dist NOGT_CONTAINER=1
VOLUME /data
EXPOSE 7420
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/nogt", "health"]
ENTRYPOINT ["/nogt"]
# --allow-all-interfaces is safe here: the container's port mapping decides exposure.
# --behind-proxy trusts the X-Forwarded-* headers of whoever reaches the port: publish it only to
# the proxy (compose.yaml binds it to 127.0.0.1), never with a plain -p 7420:7420.
CMD ["serve", "--driver", "none", "--machine", "hub", "--host", "0.0.0.0", "--port", "7420", \
     "--allow-all-interfaces", "--behind-proxy", "--allow-sleep"]
