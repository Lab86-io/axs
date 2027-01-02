# The image ghcr.io/lab86-io/access. Run scripts/build.sh first; this only copies.
#   docker run --rm -it -v ~/.access:/root/.access ghcr.io/lab86-io/access HOST
#   docker run -d -p 7422:7422/udp -p 7422:7422 -v access:/root/.access ghcr.io/lab86-io/access serve
FROM alpine:3
ARG TARGETARCH
COPY --chmod=755 dist/access-linux-$TARGETARCH /usr/local/bin/access
ENTRYPOINT ["access"]
EXPOSE 7422/udp 7422/tcp
