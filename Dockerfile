# The browser client's only dependency: the livekit-client bundle, pinned by package-lock.json.
FROM docker.io/library/node:24-slim AS client
WORKDIR /src
COPY package.json package-lock.json ./
RUN npm ci --no-audit --no-fund

FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY web/ web/
COPY --from=client /src/node_modules/livekit-client/dist/livekit-client.esm.mjs web/static/vendor/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/huddle ./cmd/huddle

# The SFU itself, from LiveKit's official image (a static binary).
FROM docker.io/livekit/livekit-server:v1.13.11 AS livekit

FROM gcr.io/distroless/static-debian12
COPY --from=livekit /livekit-server /usr/local/bin/livekit-server
COPY --from=build /out/huddle /usr/local/bin/huddle
ENV HUDDLE_LIVEKIT_BINARY=/usr/local/bin/livekit-server
EXPOSE 8080 7881/tcp 7881/udp
ENTRYPOINT ["/usr/local/bin/huddle"]
