FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -buildvcs=false -o /out/loom .

FROM alpine:3
RUN apk add --no-cache ca-certificates
COPY --from=build /out/loom /usr/local/bin/loom
WORKDIR /data
ENTRYPOINT ["/usr/local/bin/loom"]
CMD ["-db", "/data/loom.db", "-addr", "0.0.0.0:18080"]
