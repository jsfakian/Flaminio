#!/usr/bin/env bash
# The metadata service, beside each etcd member. Usage: meta.sh up | flags | down | status
#   up   LISTEN (overlay address:port), ETCD (comma-separated endpoints), TRUST_DOMAIN; the
#        binary was copied to ~/flaminio-meta by lab.sh
#   flags  VOLUME_EXPANSION=0|1, QOS=0|1, one or both: writes the server's flags that are off by default, and restarts
#        it. One that is not given stays as it is; `up` keeps them all
# It runs as an unprivileged, sandboxed systemd service. Its two pairs are in /etc/flaminio/meta-pki,
# readable by root and the group flaminio-meta-pki, which has no member but this service: it reads
# them where a renewal replaces them (ADR 0013). The CAs and the token key, read once, stay root-only
# in /etc/flaminio/pki and reach it as systemd credentials.

unit=/etc/systemd/system/flaminio-meta.service
flags_file=/etc/flaminio/meta-flags

present() { sudo sed -n 's/^FLAGS=//p' "$flags_file" 2>/dev/null || true; }

# known BINARY FLAG...: a binary that does not know a flag would only crash, and be started again for ever.
known() {
    local bin=$1 usage flag
    shift
    (($# > 0)) || return 0
    usage=$("$bin" serve --help 2>&1) || true
    for flag; do
        grep -qE -- "^ +-${flag#--}( |$)" <<<"$usage" ||
            die "the flaminio-meta to run has no $flag: nothing changed. Install one that has it (make meta-up), or take the flag out of $flags_file"
    done
}

case "${1:-status}" in
    up)
        : "${LISTEN:?}" "${ETCD:?}" "${TRUST_DOMAIN:?}"
        # Before anything changes: a unit of the old layout goes on running.
        for f in meta meta-etcd; do
            sudo test -f "/etc/flaminio/meta-pki/$f.crt" ||
                die "no /etc/flaminio/meta-pki/$f.crt: run make pki-issue first (docs/lab.md, Certificates and their renewal); nothing changed"
        done
        read -ra flags <<<"$(present)"
        ((${#flags[@]} == 0)) || chmod +x ~/flaminio-meta
        known ~/flaminio-meta "${flags[@]}"
        sudo install -m 755 ~/flaminio-meta /usr/local/bin/flaminio-meta
        sudo tee "$unit" >/dev/null <<UNIT
[Unit]
Description=Flaminio metadata service
After=network-online.target flaminio-etcd.service
Wants=network-online.target

[Service]
EnvironmentFile=-$flags_file
LoadCredential=ca.crt:/etc/flaminio/pki/ca.crt
LoadCredential=etcd-ca.crt:/etc/flaminio/pki/etcd-ca.crt
LoadCredential=token.key:/etc/flaminio/pki/token.key
ExecStart=/usr/local/bin/flaminio-meta serve --listen $LISTEN --etcd $ETCD --trust-domain $TRUST_DOMAIN \\
  --token-key \${CREDENTIALS_DIRECTORY}/token.key \\
  --tls-cert /etc/flaminio/meta-pki/meta.crt --tls-key /etc/flaminio/meta-pki/meta.key \\
  --tls-ca \${CREDENTIALS_DIRECTORY}/ca.crt \\
  --etcd-cert /etc/flaminio/meta-pki/meta-etcd.crt --etcd-key /etc/flaminio/meta-pki/meta-etcd.key \\
  --etcd-ca \${CREDENTIALS_DIRECTORY}/etcd-ca.crt \$FLAGS
Restart=on-failure
RestartSec=2
DynamicUser=yes
SupplementaryGroups=flaminio-meta-pki
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
CapabilityBoundingSet=
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
SystemCallFilter=@system-service

[Install]
WantedBy=multi-user.target
UNIT
        sudo systemctl daemon-reload
        sudo systemctl enable --quiet flaminio-meta
        sudo systemctl reset-failed flaminio-meta 2>/dev/null || true # after a crash loop
        sudo systemctl restart flaminio-meta
        log "flaminio-meta listening on $LISTEN"
        ;;
    flags)
        [[ -n ${VOLUME_EXPANSION:-}${QOS:-} && ${VOLUME_EXPANSION:-0}${QOS:-0} =~ ^[01][01]$ ]] || die "VOLUME_EXPANSION and QOS must be 0 or 1, one of them at least"
        sudo grep -qxF "EnvironmentFile=-$flags_file" "$unit" 2>/dev/null || die "flaminio-meta's unit reads no flags: run make meta-up first; nothing changed"
        read -ra old <<<"$(present)"
        flags=()
        for flag in "${old[@]}"; do
            case $flag in
                --volume-expansion) [[ -z ${VOLUME_EXPANSION:-} ]] || continue ;;
                --qos) [[ -z ${QOS:-} ]] || continue ;;
            esac
            flags+=("$flag")
        done
        [[ ${VOLUME_EXPANSION:-0} == 0 ]] || flags+=(--volume-expansion)
        [[ ${QOS:-0} == 0 ]] || flags+=(--qos)
        known /usr/local/bin/flaminio-meta "${flags[@]}"
        printf 'FLAGS=%s\n' "${flags[*]}" | sudo install -m 644 /dev/stdin "$flags_file"
        sudo systemctl reset-failed flaminio-meta 2>/dev/null || true # after a crash loop
        sudo systemctl restart flaminio-meta
        log "flaminio-meta restarted with the flags: ${flags[*]:-none}"
        ;;
    down)
        sudo systemctl stop flaminio-meta 2>/dev/null || true
        log "flaminio-meta stopped"
        ;;
    status) echo "  flaminio-meta: $(systemctl is-active flaminio-meta 2>/dev/null)" ;;
    *) die "usage: meta.sh up|flags|down|status" ;;
esac
