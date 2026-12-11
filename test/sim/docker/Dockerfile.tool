# Simulator tool image: the edge (Cloudflare stand-in), the GitHub release
# mirror and the attacker all run from it. curl is the attacker's client.
FROM alpine:3
RUN apk add --no-cache curl ca-certificates
COPY simnet /usr/local/bin/simnet
ENTRYPOINT ["/usr/local/bin/simnet"]
