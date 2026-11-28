FROM --platform=$BUILDPLATFORM golang:1.27.4 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/proxy ./cmd/proxy

FROM scratch
COPY --from=build /out/proxy /proxy
COPY config/proxy.compose.json /config/proxy.json
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/proxy", "-config", "/config/proxy.json"]
