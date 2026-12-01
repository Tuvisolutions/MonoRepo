# Full build (use where a Go toolchain image and module downloads are fine).
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/mailstudio ./cmd/mailstudio

FROM alpine:3.20
COPY --from=build /out/mailstudio /app/mailstudio
USER 10001:10001
EXPOSE 8095
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s CMD ["/app/mailstudio", "healthcheck"]
ENTRYPOINT ["/app/mailstudio"]
CMD ["serve"]
