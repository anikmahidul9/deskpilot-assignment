# Build context is the workspace root so the unmodified DeskPilot_Starter_Kit
# data can be baked into the image. See docker-compose.yml.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY deskpilot/go.mod deskpilot/go.sum ./
RUN go mod download
COPY deskpilot/ ./
COPY DeskPilot_Starter_Kit/inbox.json /src/data/inbox.json
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/deskpilot ./cmd/api && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/replay ./cmd/replay

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=build /out/deskpilot /usr/local/bin/deskpilot
COPY --from=build /out/replay /usr/local/bin/replay
COPY --from=build /src/data/inbox.json /app/data/inbox.json
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/deskpilot"]
