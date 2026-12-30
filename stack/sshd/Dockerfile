FROM alpine:3.25
RUN apk add --no-cache openssh-server openssh-keygen \
 && adduser -D -s /bin/sh tunnel \
 && sed -i 's/^tunnel:!/tunnel:*/' /etc/shadow \
 && mkdir -p /home/tunnel/.ssh
COPY sshd_config /etc/ssh/sshd_config
COPY entrypoint.sh keygen.sh /
RUN chmod 755 /entrypoint.sh /keygen.sh
EXPOSE 22
ENTRYPOINT ["/entrypoint.sh"]
