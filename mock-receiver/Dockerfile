# mock-receiver — multi-stage build (module github.com/.../mock-receiver)
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/mock ./

FROM gcr.io/distroless/static-debian12
COPY --from=build /out/mock /mock
EXPOSE 9099
ENTRYPOINT ["/mock"]
