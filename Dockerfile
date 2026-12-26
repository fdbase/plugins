# ==============================================================================
# FDBase Official Plugin Sidecar Images (Tier 3 OCI)
#   - Builds static CGO_ENABLED=0 plugin binaries against formal extsdk
#   - Minimal scratch runtime with CA certificates, running strictly as UID 10002
# ==============================================================================

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder-base
WORKDIR /src
ENV GOPROXY=https://proxy.golang.org,direct

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Generic parameterized builder (used by runtime-plugin target)
FROM builder-base AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
ARG PLUGIN_PKG=./channel-slack
ARG PLUGIN_BIN=fdbase-plugin

RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o "/out/${PLUGIN_BIN}" "${PLUGIN_PKG}" && \
    chmod 0755 "/out/${PLUGIN_BIN}" && \
    cp "/out/${PLUGIN_BIN}" /out/fdbase-plugin

FROM scratch AS runtime-plugin
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official Tier C out-of-process sidecar plugin (UID 10002)"

COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/fdbase-plugin /usr/local/bin/fdbase-plugin

USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# ==============================================================================
# Dedicated multi-arch targets for Office Suite & M365 sidecar plugins
# ==============================================================================

FROM builder-base AS builder-ext-office-preview
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-office-preview && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-office-preview
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-office-preview sidecar plugin (UID 10002)"
COPY --from=builder-ext-office-preview /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-office-preview /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-office-tools
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-office-tools && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-office-tools
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-office-tools sidecar plugin (UID 10002)"
COPY --from=builder-ext-office-tools /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-office-tools /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-office-refinery-pro
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.16.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-office-refinery-pro && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-office-refinery-pro
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-office-refinery-pro Tier-3 high-precision document parsing sidecar adapter (UID 10002)"
COPY --from=builder-ext-office-refinery-pro /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-office-refinery-pro /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-office-wopi
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-office-wopi && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-office-wopi
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-office-wopi sidecar plugin (UID 10002)"
COPY --from=builder-ext-office-wopi /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-office-wopi /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-office-wps
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-office-wps && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-office-wps
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-office-wps sidecar plugin (UID 10002)"
COPY --from=builder-ext-office-wps /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-office-wps /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-office-yozo
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-office-yozo && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-office-yozo
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-office-yozo sidecar plugin (UID 10002)"
COPY --from=builder-ext-office-yozo /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-office-yozo /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-m365
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.9.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-m365 && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-m365
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-m365 sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-m365 /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-m365 /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-feishu-bitable
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-feishu-bitable && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-feishu-bitable
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-feishu-bitable sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-feishu-bitable /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-feishu-bitable /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# ==============================================================================
# Dedicated multi-arch targets for Project Management & External PM Connectors
# ==============================================================================

FROM builder-base AS builder-ext-pm
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-pm && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-pm
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-pm project management sidecar plugin (UID 10002)"
COPY --from=builder-ext-pm /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-pm /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-github
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-github && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-github
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-github PM connector sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-github /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-github /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-linear
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-linear && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-linear
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-linear PM connector sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-linear /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-linear /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-jira
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-jira && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-jira
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-jira PM connector sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-jira /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-jira /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-feishu-project
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-feishu-project && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-feishu-project
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-feishu-project PM connector sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-feishu-project /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-feishu-project /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# ==============================================================================
# Dedicated multi-arch targets for Business & Operations Flagship plugins
# ==============================================================================

FROM builder-base AS builder-ext-external-portal
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-external-portal && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-external-portal
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-external-portal sidecar plugin (UID 10002)"
COPY --from=builder-ext-external-portal /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-external-portal /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-matrix-extractor
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-matrix-extractor && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-matrix-extractor
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-matrix-extractor sidecar plugin (UID 10002)"
COPY --from=builder-ext-matrix-extractor /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-matrix-extractor /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-ambient-capture
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-ambient-capture && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-ambient-capture
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-ambient-capture sidecar plugin (UID 10002)"
COPY --from=builder-ext-ambient-capture /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-ambient-capture /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-atomic-handover
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-atomic-handover && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-atomic-handover
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-atomic-handover sidecar plugin (UID 10002)"
COPY --from=builder-ext-atomic-handover /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-atomic-handover /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-ceo-cockpit
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-ceo-cockpit && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-ceo-cockpit
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-ceo-cockpit sidecar plugin (UID 10002)"
COPY --from=builder-ext-ceo-cockpit /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-ceo-cockpit /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# ==============================================================================
# Dedicated multi-arch targets for Wave-2 Business & Governance L2 App plugins
# ==============================================================================

FROM builder-base AS builder-ext-scenario-sandbox
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-scenario-sandbox && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-scenario-sandbox
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-scenario-sandbox sidecar plugin (UID 10002)"
COPY --from=builder-ext-scenario-sandbox /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-scenario-sandbox /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-approval-flow
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-approval-flow && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-approval-flow
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-approval-flow sidecar plugin (UID 10002)"
COPY --from=builder-ext-approval-flow /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-approval-flow /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-ai-exam-bench
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-ai-exam-bench && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-ai-exam-bench
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-ai-exam-bench sidecar plugin (UID 10002)"
COPY --from=builder-ext-ai-exam-bench /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-ai-exam-bench /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-ai-ledger
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-ai-ledger && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-ai-ledger
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-ai-ledger sidecar plugin (UID 10002)"
COPY --from=builder-ext-ai-ledger /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-ai-ledger /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-erp-sync
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-erp-sync && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-erp-sync
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-erp-sync sidecar plugin (UID 10002)"
COPY --from=builder-ext-erp-sync /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-erp-sync /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# ==============================================================================
# Dedicated multi-arch targets for Standalone IM Channels & Cloud Drive Connectors
# ==============================================================================

FROM builder-base AS builder-channel-slack
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-slack && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-slack
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-slack IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-slack /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-slack /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-telegram
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-telegram && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-telegram
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-telegram IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-telegram /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-telegram /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-dingtalk
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-dingtalk && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-dingtalk
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-dingtalk IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-dingtalk /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-dingtalk /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-wechat-clawbot
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-wechat-clawbot && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-wechat-clawbot
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-wechat-clawbot IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-wechat-clawbot /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-wechat-clawbot /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-discord
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-discord && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-discord
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-discord IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-discord /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-discord /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-whatsapp-cloud
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-whatsapp-cloud && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-whatsapp-cloud
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-whatsapp-cloud IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-whatsapp-cloud /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-whatsapp-cloud /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-teams
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-teams && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-teams
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-teams IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-teams /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-teams /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-feishu
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-feishu && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-feishu
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-feishu IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-feishu /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-feishu /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-wecom
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-wecom && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-wecom
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-wecom IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-wecom /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-wecom /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-channel-email
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./channel-email && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS channel-email
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official channel-email IM sidecar plugin (UID 10002)"
COPY --from=builder-channel-email /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-channel-email /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-gdrive
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-gdrive && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-gdrive
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-gdrive cloud drive connector sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-gdrive /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-gdrive /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-conn-feishu-drive
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-conn-feishu-drive && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-conn-feishu-drive
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-conn-feishu-drive cloud drive connector sidecar plugin (UID 10002)"
COPY --from=builder-ext-conn-feishu-drive /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-conn-feishu-drive /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-tencent-meeting
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.1.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-tencent-meeting && \
    chmod 0755 /out/fdbase-plugin

FROM alpine:3.21 AS ext-tencent-meeting
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-tencent-meeting sidecar plugin with ffmpeg audio slimming (UID 10002)"
RUN apk add --no-cache ca-certificates ffmpeg && \
    addgroup -g 10002 -S plugin && \
    adduser -u 10002 -S -G plugin -H plugin
COPY --from=builder-ext-tencent-meeting /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-webhook-ingest
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.10.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-webhook-ingest && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-webhook-ingest
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-webhook-ingest voice webhook and Omi device card sidecar plugin (UID 10002)"
COPY --from=builder-ext-webhook-ingest /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-webhook-ingest /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

# ==============================================================================
# Dedicated multi-arch targets for Office Suite Native Apps (Slides, Doc, Whiteboard, Sheet)
# ==============================================================================

FROM builder-base AS builder-ext-slides
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.12.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-slides && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-slides
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-slides declarative card-flow presentation sidecar plugin (UID 10002)"
COPY --from=builder-ext-slides /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-slides /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-doc
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.12.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-doc && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-doc
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-doc rich block document and realtime collab sidecar plugin (UID 10002)"
COPY --from=builder-ext-doc /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-doc /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-whiteboard
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.12.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-whiteboard && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-whiteboard
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-whiteboard dual-mode collaborative whiteboard sidecar plugin (UID 10002)"
COPY --from=builder-ext-whiteboard /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-whiteboard /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-sheet
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.12.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-sheet && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-sheet
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-sheet freeform spreadsheet and financial modeling sidecar plugin (UID 10002)"
COPY --from=builder-ext-sheet /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-sheet /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]

FROM builder-base AS builder-ext-mail-archive
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.1.0
RUN mkdir -p /out && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false \
      -ldflags="-s -w -X main.Version=${VERSION}" \
      -o /out/fdbase-plugin ./ext-mail-archive && \
    chmod 0755 /out/fdbase-plugin

FROM scratch AS ext-mail-archive
LABEL org.opencontainers.image.source="https://github.com/fdbase/plugins" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.description="FDBase official ext-mail-archive enterprise mail archive, wash-on-ingest, and Ontology memory sidecar plugin (UID 10002)"
COPY --from=builder-ext-mail-archive /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder-ext-mail-archive /out/fdbase-plugin /usr/local/bin/fdbase-plugin
USER 10002:10002
ENTRYPOINT ["/usr/local/bin/fdbase-plugin"]
