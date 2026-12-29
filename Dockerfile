# Delistd, unmodified, from the release whose broker lists are in
# internal/brokers/data. scripts/update-delistd.sh changes both together.
FROM ghcr.io/drumandbytes/delistd:v3.10.0@sha256:1e94f85cd723c73d05b0f3452869d537274c9c2454de8511abd587dab6c14862 AS delistd

# Compiles for the other platform too, so building for arm64 needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27-trixie AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# docker build --target test .
FROM source AS test
COPY --from=delistd /usr/local/bin/delistd /usr/local/bin/delistd
ENV EXPUNGE_TEST_REQUIRE_DELISTD=1
RUN go vet ./... && go test ./...

FROM source AS build
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/expunge ./cmd/expunge
# The licenses of what is compiled in have to come with the program.
RUN install -D -m 0644 "$(go env GOROOT)/LICENSE" /out/licenses/go/LICENSE && \
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/expunge | sort -u | \
    while read -r module dir; do \
      for file in "$dir"/LICENSE* "$dir"/COPYING* "$dir"/NOTICE*; do \
        if [ -f "$file" ]; then install -D -m 0644 "$file" "/out/licenses/$module/$(basename "$file")"; fi; \
      done; \
    done
# A new volume takes over the owner and the mode of this directory.
RUN install -d -m 0700 /out/root/data

# Has no shell and runs as user 65532.
FROM gcr.io/distroless/static-debian13:nonroot
LABEL org.opencontainers.image.title="Expunge" \
      org.opencontainers.image.description="Asks data brokers to delete a person's data" \
      org.opencontainers.image.source="https://github.com/ricolehn/expunge"
COPY --from=build /out/expunge /usr/local/bin/expunge
COPY --from=build /out/licenses /usr/share/licenses
COPY --from=build --chown=65532:65532 /out/root /
COPY --from=delistd /usr/local/bin/delistd /usr/local/bin/delistd
COPY internal/brokers/data/LICENSE.delistd /usr/share/licenses/delistd/LICENSE
# Everything that has to last is in here, also the key for the mail password
# that Delistd stores: Expunge sets DELISTD_MACHINE_ID_FILE for it.
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=10s --start-period=15s CMD ["/usr/local/bin/expunge", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/expunge"]
CMD ["serve"]
