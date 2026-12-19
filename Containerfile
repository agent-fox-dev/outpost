# Built with Podman (podman build, or podman compose up --build).
# Builds the outpost binary and runs `outpost serve` as a non-root user,
# with its configuration and data under /data (a volume); compose.yaml runs
# it as uid 0 instead, to hold the host's Podman socket.
FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/outpost ./cmd/outpost

FROM docker.io/library/alpine:3.21
# git reaches plain Git hubs (git ls-remote).
RUN apk add --no-cache git
RUN addgroup -S outpost && adduser -S -G outpost -H -h /data outpost \
    && mkdir -p /data/config /data/data \
    && chown -R outpost:outpost /data
COPY --from=build /out/outpost /usr/local/bin/outpost
# apikit reads /data/config/config.toml when it exists (defaults otherwise:
# port 8080 on every interface) and keeps its database in /data/data.
ENV XDG_CONFIG_HOME=/data/config XDG_DATA_HOME=/data/data
USER outpost
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["outpost"]
CMD ["serve"]
