FROM golang:1.27.4 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/olorin ./cmd/olorin

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/olorin /olorin
USER nonroot:nonroot
ENTRYPOINT ["/olorin"]
