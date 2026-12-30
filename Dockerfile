FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY main.go demo.go main_test.go monitoring.go schema.sql ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/lane-ledger .

FROM alpine:3.23
COPY --from=build /out/lane-ledger /usr/local/bin/lane-ledger
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/lane-ledger"]
