# customer-service — multi-stage build (module github.com/.../customer-service)
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/customerservice ./cmd/customerservice

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/customerservice /customerservice
EXPOSE 8080
ENTRYPOINT ["/customerservice"]
