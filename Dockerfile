FROM golang:1.27-trixie AS build

WORKDIR /work

COPY go.mod .
COPY go.sum .

RUN go mod download

COPY . .

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"

FROM gcr.io/distroless/static-debian13

WORKDIR /app

COPY --from=build /work/mcstatus-exporter /app/mcstatus-exporter

EXPOSE 8080
CMD ["/app/mcstatus-exporter"]
