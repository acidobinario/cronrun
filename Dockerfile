FROM golang:1-alpine AS build
WORKDIR /src
COPY go.mod *.go webui.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /cronrun .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=docker:cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=build /cronrun /cronrun
ENV CRONRUN_DIR=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/cronrun"]
CMD ["serve", "--host", "0.0.0.0"]
