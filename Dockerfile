ARG go_build_image=golang
ARG go_build_tag=1.26-bookworm

ARG app_image=debian
ARG app_tag=bookworm-slim

FROM ${go_build_image}:${go_build_tag} AS go_build
RUN mkdir -p /build
WORKDIR /build
COPY . /build
# The version the binary reports: the context leaves .git out, so Go has none to stamp. Without it
# the binary reports (devel).
ARG version=""
RUN go build -v -trimpath -ldflags "-s -w -X github.com/hekmon/deepseek-41f-rp/internal/version.release=${version}" -o deepseek-41f-rp .

FROM ${app_image}:${app_tag}
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/* \
    && groupadd -r deepseek41frp && useradd -r -g deepseek41frp deepseek41frp
COPY --from=go_build /build/deepseek-41f-rp /usr/bin/deepseek-41f-rp
RUN chown deepseek41frp:deepseek41frp /usr/bin/deepseek-41f-rp
USER deepseek41frp

EXPOSE 9000

ENTRYPOINT ["/usr/bin/deepseek-41f-rp"]

# The port is the proxy's own setting: probe the one DEEPSEEK41F_RP_PORT names, 9000 otherwise
HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD curl -f "http://localhost:${DEEPSEEK41F_RP_PORT:-9000}/health" || exit 1
