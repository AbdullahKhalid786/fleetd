# fleetd image: static binary on distroless. Build from the repo root:
#   docker build -f deploy/k8s/Dockerfile -t fleetd:dev .
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /fleetd ./cmd/fleetd

FROM gcr.io/distroless/static-debian12
COPY --from=build /fleetd /fleetd
EXPOSE 7070 9090
ENTRYPOINT ["/fleetd"]
