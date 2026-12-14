#!/bin/bash
# Install one rental site on an Ubuntu/Debian server. Run once per domain;
# every site gets its own database, uploads folder, secret and two ports.
#
#   sudo SITE=rentnridecar DOMAIN=rentnridecar.com PUBLIC_PORT=8091 ADMIN_PORT=8092 EMAIL=you@example.com bash install-site.sh
#   sudo SITE=nurfl        DOMAIN=nurfl.com        PUBLIC_PORT=8093 ADMIN_PORT=8094 EMAIL=you@example.com bash install-site.sh
#
#   Customer site: https://www.DOMAIN      (DOMAIN redirects there)
#   Admin:         https://my.DOMAIN/FYI/admin
#
# Safe to re-run: keeps the existing database, secrets and uploads.
# Updates for all sites later: sudo rental-deploy
set -euo pipefail

: "${SITE:?set SITE, e.g. SITE=rentnridecar}"
: "${DOMAIN:?set DOMAIN, e.g. DOMAIN=rentnridecar.com}"
: "${PUBLIC_PORT:?set PUBLIC_PORT, e.g. 8091}"
: "${ADMIN_PORT:?set ADMIN_PORT, e.g. 8092}"
: "${EMAIL:?set EMAIL for SSL certificate notices}"
[[ $SITE =~ ^[a-z][a-z0-9_]*$ ]] || { echo "SITE must be lowercase letters/digits/_"; exit 1; }
[ "$(id -u)" = 0 ] || { echo "Run with sudo"; exit 1; }

REPO=${REPO:-https://github.com/jobaid/Rental.git}
SRC=/opt/rental/src
BIN=/opt/rental/rental-server
CONF=/etc/nginx/sites-available/rental-$SITE.conf

echo "==> [$SITE] packages"
apt-get update -y
apt-get install -y git nginx postgresql curl openssl certbot python3-certbot-nginx dnsutils

echo "==> Go"
if ! /usr/local/go/bin/go version 2>/dev/null | grep -qE 'go1\.(2[2-9]|[3-9][0-9])'; then
  curl -fsSL "https://go.dev/dl/go1.22.12.linux-$(dpkg --print-architecture).tar.gz" -o /tmp/go.tgz
  rm -rf /usr/local/go && tar -C /usr/local -xzf /tmp/go.tgz
fi
export PATH=$PATH:/usr/local/go/bin

echo "==> nginx: make sure no other site already answers for $DOMAIN"
others=$(grep -rlF "$DOMAIN" /etc/nginx/sites-enabled/ 2>/dev/null | xargs -r readlink -f | grep -vxF "$CONF" || true)
if [ -n "$others" ] && [ "${FORCE:-}" != 1 ]; then
  echo "STOP: these nginx files already serve $DOMAIN:"; echo "$others"
  echo "Disable them first (or re-run with FORCE=1 to install anyway)."; exit 1
fi

echo "==> code + build (shared by all sites)"
id rental >/dev/null 2>&1 || useradd --system --home /opt/rental --shell /usr/sbin/nologin rental
mkdir -p /opt/rental
if [ -d $SRC/.git ]; then git -C $SRC pull --ff-only; else git clone "$REPO" $SRC; fi
(cd $SRC/backend && CGO_ENABLED=0 go build -o $BIN.new ./cmd/server && mv $BIN.new $BIN)

echo "==> [$SITE] secrets + database"
mkdir -p /etc/rental && chmod 700 /etc/rental
SECRETS=/etc/rental/$SITE.secrets
if [ ! -f "$SECRETS" ]; then
  (umask 077; printf 'DB_PASS=%s\nJWT_SECRET=%s\n' "$(openssl rand -hex 24)" "$(openssl rand -hex 32)" > "$SECRETS")
fi
# shellcheck disable=SC1090
. "$SECRETS"
DB=rental_$SITE
sudo -u postgres psql -v ON_ERROR_STOP=1 -q <<SQL
DO \$\$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '$DB') THEN
    CREATE ROLE $DB LOGIN PASSWORD '$DB_PASS';
  END IF;
END \$\$;
SQL
sudo -u postgres psql -tAc "SELECT 1 FROM pg_database WHERE datname='$DB'" | grep -q 1 || sudo -u postgres createdb -O "$DB" "$DB"
sudo -u postgres psql -q -d "$DB" -c 'CREATE EXTENSION IF NOT EXISTS pgcrypto; CREATE EXTENSION IF NOT EXISTS btree_gist;'

UPLOADS=/var/lib/rental/$SITE/uploads
mkdir -p "$UPLOADS" && chown -R rental:rental /var/lib/rental/$SITE

for kind in app admin; do
  port=$PUBLIC_PORT; [ $kind = admin ] && port=$ADMIN_PORT
  (umask 077; cat > /etc/rental/$SITE-$kind.env <<EOF
PORT=$port
DATABASE_URL=postgres://$DB:$DB_PASS@127.0.0.1:5432/$DB?sslmode=disable
JWT_SECRET=$JWT_SECRET
UPLOAD_DIR=$UPLOADS
PUBLIC_BASE=https://www.$DOMAIN
EOF
)
done

echo "==> systemd"
cat > /etc/systemd/system/rental@.service <<'EOF'
[Unit]
Description=Rental software (%i)
After=network.target postgresql.service

[Service]
User=rental
EnvironmentFile=/etc/rental/%i.env
WorkingDirectory=/opt/rental
ExecStart=/opt/rental/rental-server
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
# Public process first: it runs DB migrations; admin starts once it is healthy.
systemctl enable --now rental@$SITE-app
systemctl restart rental@$SITE-app
for i in $(seq 1 30); do curl -sf http://127.0.0.1:$PUBLIC_PORT/healthz >/dev/null && break; sleep 1; done
systemctl enable --now rental@$SITE-admin
systemctl restart rental@$SITE-admin

echo "==> nginx"
cat > /etc/nginx/rental-proxy.conf <<'EOF'
proxy_set_header Host $host;
proxy_set_header X-Real-IP $remote_addr;
proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
proxy_set_header X-Forwarded-Proto $scheme;
EOF
cat > "$CONF" <<EOF
# rental site: $SITE ($DOMAIN) - public :$PUBLIC_PORT, admin :$ADMIN_PORT
server {
  listen 80;
  server_name $DOMAIN;
  return 301 \$scheme://www.$DOMAIN\$request_uri;
}

server {
  listen 80;
  server_name www.$DOMAIN;
  client_max_body_size 25m;
  location ~ ^/(admin|FYI)(/|\$) { return 404; }
  location / { proxy_pass http://127.0.0.1:$PUBLIC_PORT; include /etc/nginx/rental-proxy.conf; }
}

server {
  listen 80;
  server_name my.$DOMAIN;
  client_max_body_size 4g;      # backup restore uploads
  proxy_read_timeout 900s;      # big restores take minutes
  proxy_send_timeout 900s;
  location = /          { return 302 /FYI/admin; }
  location = /FYI       { return 302 /FYI/admin; }
  location = /FYI/      { return 302 /FYI/admin; }
  location = /FYI/admin { return 302 /admin/login; }
  location /FYI/admin/ {
    rewrite ^/FYI/admin/(.*)\$ /admin/\$1 break;
    proxy_pass http://127.0.0.1:$ADMIN_PORT; include /etc/nginx/rental-proxy.conf;
  }
  location / { proxy_pass http://127.0.0.1:$ADMIN_PORT; include /etc/nginx/rental-proxy.conf; }
}
EOF
ln -sf "$CONF" /etc/nginx/sites-enabled/rental-$SITE.conf
nginx -t && systemctl reload nginx
if command -v ufw >/dev/null && ufw status | grep -q 'Status: active'; then ufw allow 'Nginx Full'; fi

echo "==> rental-deploy (updates every site)"
cat > /usr/local/bin/rental-deploy <<'EOF'
#!/bin/bash
set -euo pipefail
export PATH=$PATH:/usr/local/go/bin
git -C /opt/rental/src pull --ff-only
(cd /opt/rental/src/backend && CGO_ENABLED=0 go build -o /opt/rental/rental-server.new ./cmd/server)
mv /opt/rental/rental-server.new /opt/rental/rental-server
for env in /etc/rental/*-app.env /etc/rental/*-admin.env; do
  [ -f "$env" ] || continue
  unit=rental@$(basename "$env" .env)
  systemctl restart "$unit"
  port=$(sed -n 's/^PORT=//p' "$env")
  for i in $(seq 1 30); do curl -sf "http://127.0.0.1:$port/healthz" >/dev/null && break; sleep 1; done
  curl -sf "http://127.0.0.1:$port/healthz" >/dev/null && echo "OK   $unit (:$port)" || echo "FAIL $unit (:$port) - see: journalctl -u $unit -n 50"
done
EOF
chmod +x /usr/local/bin/rental-deploy

echo "==> HTTPS"
ME=$(curl -s https://api.ipify.org || true)
ok=1
for h in $DOMAIN www.$DOMAIN my.$DOMAIN; do
  ip=$(dig +short "$h" A | tail -1)
  [ "$ip" = "$ME" ] || { echo "   $h -> ${ip:-none} (this server is $ME)"; ok=0; }
done
if [ $ok = 1 ]; then
  certbot --nginx -d "$DOMAIN" -d "www.$DOMAIN" -d "my.$DOMAIN" --redirect --agree-tos --non-interactive -m "$EMAIL"
else
  echo "   DNS does not point here yet. When it does, run:"
  echo "   certbot --nginx -d $DOMAIN -d www.$DOMAIN -d my.$DOMAIN --redirect --agree-tos -m $EMAIL"
fi

for p in $PUBLIC_PORT $ADMIN_PORT; do
  curl -sf http://127.0.0.1:$p/healthz >/dev/null && echo "OK   port $p" || echo "FAIL port $p"
done
echo
echo "Done: $SITE"
echo "  Customer site: https://www.$DOMAIN"
echo "  Admin:         https://my.$DOMAIN/FYI/admin   (first time: https://my.$DOMAIN/admin/setup)"
echo "  Secrets:       $SECRETS   Uploads: $UPLOADS"
