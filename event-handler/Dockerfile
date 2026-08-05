# event-handler — multi-stage build (module github.com/.../event-handler)
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/eventhandler ./cmd/eventhandler

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/eventhandler /eventhandler
EXPOSE 8090
ENTRYPOINT ["/eventhandler"]
