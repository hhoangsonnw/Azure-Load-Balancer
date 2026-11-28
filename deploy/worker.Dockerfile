FROM --platform=$BUILDPLATFORM golang:1.27.4 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/worker ./cmd/worker

FROM scratch
COPY --from=build /out/worker /worker
COPY config/worker.json /config/worker.json
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/worker", "-config", "/config/worker.json", "-listen", ":8080"]
