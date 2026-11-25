FROM node:24.22.0-trixie-slim AS node-runtime
FROM golang:1.27.4 AS go-runtime

FROM node-runtime AS dependencies
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci

FROM dependencies AS production-dependencies
RUN npm prune --omit=dev

FROM ubuntu:26.04 AS toolchain
COPY --from=node-runtime /usr/local /usr/local
COPY --from=go-runtime /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git openssh-client bash coreutils findutils tar unzip ripgrep jq curl python3 python3-venv python3-pip make g++ \
    && rm -rf /var/lib/apt/lists/*
# Pinned static CLIs for the build host's architecture. runner/checksums.sha256
# holds each file's reviewed checksum; a missing line fails the build.
COPY runner/checksums.sha256 /tmp/checksums.sha256
RUN set -e; arch="$(dpkg --print-architecture)"; cd /tmp; \
    fetch() { curl -fsSL "$1" -o "$2"; grep "  $2\$" checksums.sha256 | sha256sum -c -; }; \
    fetch "https://github.com/cli/cli/releases/download/v2.102.0/gh_2.102.0_linux_${arch}.tar.gz" "gh_2.102.0_linux_${arch}.tar.gz"; \
    tar -xzf "gh_2.102.0_linux_${arch}.tar.gz"; install -m 0755 "gh_2.102.0_linux_${arch}/bin/gh" /usr/local/bin/gh; \
    fetch "https://dl.gitea.com/tea/0.16.0/tea-0.16.0-linux-${arch}" "tea-0.16.0-linux-${arch}"; \
    install -m 0755 "tea-0.16.0-linux-${arch}" /usr/local/bin/tea; \
    fetch "https://get.helm.sh/helm-v3.22.1-linux-${arch}.tar.gz" "helm-v3.22.1-linux-${arch}.tar.gz"; \
    tar -xzf "helm-v3.22.1-linux-${arch}.tar.gz"; install -m 0755 "linux-${arch}/helm" /usr/local/bin/helm; \
    fetch "https://storage.googleapis.com/skaffold/releases/v2.25.0/skaffold-linux-${arch}" "skaffold-v2.25.0-linux-${arch}"; \
    install -m 0755 "skaffold-v2.25.0-linux-${arch}" /usr/local/bin/skaffold; \
    rm -rf /tmp/*
FROM golang:1.27.4 AS go-dependencies
WORKDIR /build
COPY operator/go.mod operator/go.sum ./
RUN go mod download

FROM go-dependencies AS go-build
COPY operator/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-operator . \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-webhook ./webhook \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-feeds ./feeds \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-devices ./devicebridge \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-worker ./worker \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/agent-builder ./builder

FROM scratch AS agent
COPY --from=go-build /out/ /usr/local/bin/
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/agent-operator"]

FROM node-runtime AS mailbox
WORKDIR /app
COPY --from=production-dependencies /app/node_modules ./node_modules
COPY package.json ./
COPY mailbox ./mailbox
RUN chmod -R a+rX /app
USER node
CMD ["node", "/app/mailbox/imap.js"]

FROM toolchain AS runner
COPY --from=go-build /out/agent-worker /out/agent-builder /usr/local/bin/
ENV GOTOOLCHAIN=local
WORKDIR /workspace
USER 1000:1000
EXPOSE 9464
ENTRYPOINT ["/usr/local/bin/agent-worker"]
