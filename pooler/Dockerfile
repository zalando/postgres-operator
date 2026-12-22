ARG BASE_IMAGE=alpine:3.22
ARG PGBOUNCER_VERSION
FROM ${BASE_IMAGE} AS build_stage

RUN apk add -U --no-cache \
    autoconf \
    automake \
    curl \
    gcc \
    libc-dev \
    libevent \
    libevent-dev \
    libtool \
    make \
    openssl-dev \
    pkgconfig \
    git

WORKDIR /src

ARG PGBOUNCER_VERSION
RUN if [ -n "${PGBOUNCER_VERSION}" ]; then \
        tag="pgbouncer_$(printf '%s' "${PGBOUNCER_VERSION}" | tr '.' '_')"; \
    else \
        tag=$(git ls-remote --tags --sort='v:refname' https://github.com/pgbouncer/pgbouncer.git 'refs/tags/pgbouncer_*' | \
            awk '$2 !~ /\^\{\}$/ {sub("refs/tags/", "", $2); print $2}' | tail -n 1); \
    fi && \
    git clone --single-branch --depth 1 --branch "$tag" https://github.com/pgbouncer/pgbouncer.git .

RUN git submodule init && git submodule update

RUN ./autogen.sh && \
    ./configure --prefix=/pgbouncer --with-libevent=/usr/lib && \
    sed -i '/dist_man_MANS/d' Makefile && \
    make && \
    make install

FROM ${BASE_IMAGE}

RUN apk -U upgrade --no-cache \
    && apk --no-cache add bash c-ares ca-certificates gettext libevent openssl postgresql-client

# the operator runs pgbouncer as uid 100 / gid 101, so free these ids if the base image already uses them
RUN user=$(awk -F: '$3 == 100 {print $1}' /etc/passwd) && \
    if [ -n "$user" ]; then deluser "$user"; fi && \
    group=$(awk -F: '$3 == 101 {print $1}' /etc/group) && \
    if [ -n "$group" ]; then delgroup "$group"; fi && \
    addgroup -g 101 -S pgbouncer && \
    adduser -u 100 -S pgbouncer -G pgbouncer && \
    mkdir -p /etc/pgbouncer /var/log/pgbouncer /var/run/pgbouncer /etc/ssl/certs

COPY --from=build_stage /pgbouncer/bin/pgbouncer /bin/pgbouncer
COPY pgbouncer.ini.tmpl /etc/pgbouncer/
COPY entrypoint.sh /entrypoint.sh

RUN chown -R pgbouncer:pgbouncer \
    /var/log/pgbouncer \
    /var/run/pgbouncer \
    /etc/pgbouncer \
    /etc/ssl/certs \
    && chmod +x /entrypoint.sh

USER pgbouncer:pgbouncer
WORKDIR /etc/pgbouncer

ENTRYPOINT ["/bin/sh", "/entrypoint.sh"]
