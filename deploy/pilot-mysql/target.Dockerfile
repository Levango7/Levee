FROM ubuntu:24.04

RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    openssh-server mysql-client ca-certificates \
    && rm -rf /var/lib/apt/lists/*

COPY target-entrypoint.sh /usr/local/bin/target-entrypoint.sh
RUN chmod 0755 /usr/local/bin/target-entrypoint.sh

EXPOSE 22
ENTRYPOINT ["/usr/local/bin/target-entrypoint.sh"]
