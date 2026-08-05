# loadgen — multi-stage build (module github.com/.../loadgen)
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/loadgen ./

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/loadgen /loadgen
ENTRYPOINT ["/loadgen"]
