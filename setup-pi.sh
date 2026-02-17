#!/bin/bash
set -e

echo "=== PiCron Setup ==="

# Prompt for secrets
read -p "Admin username [admin]: " ADMIN_USER
ADMIN_USER=${ADMIN_USER:-admin}

read -sp "Admin password: " ADMIN_PASS
echo
if [ -z "$ADMIN_PASS" ]; then
    echo "Error: password cannot be empty"
    exit 1
fi

JWT_SECRET=$(openssl rand -hex 32)
echo "Generated JWT secret."

# Create data directory
mkdir -p ~/picron-data

# Make binary executable
chmod +x ~/picron

# Install PiCron service
sudo tee /etc/systemd/system/picron.service > /dev/null <<EOF
[Unit]
Description=PiCron Job Scheduler
After=network.target

[Service]
Type=simple
User=$USER
WorkingDirectory=$HOME
ExecStart=$HOME/picron
Restart=always
RestartSec=5
Environment=PORT=8080
Environment=DB_PATH=$HOME/picron-data/picron.db
Environment=JWT_SECRET=$JWT_SECRET
Environment=ADMIN_USER=$ADMIN_USER
Environment=ADMIN_PASS=$ADMIN_PASS

[Install]
WantedBy=multi-user.target
EOF

# Install ngrok service
sudo tee /etc/systemd/system/ngrok.service > /dev/null <<EOF
[Unit]
Description=ngrok tunnel
After=network-online.target picron.service
Wants=network-online.target

[Service]
Type=simple
User=$USER
ExecStart=/usr/local/bin/ngrok http 8080 --log=stdout
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
EOF

# Enable and start
sudo systemctl daemon-reload
sudo systemctl enable picron ngrok
sudo systemctl start picron ngrok

echo ""
echo "=== Services started ==="
echo ""

# Wait for ngrok to come up
sleep 4
NGROK_URL=$(curl -s http://localhost:4040/api/tunnels | python3 -c "import sys,json; print(json.load(sys.stdin)['tunnels'][0]['public_url'])" 2>/dev/null || echo "")

if [ -n "$NGROK_URL" ]; then
    echo "PiCron is live at: $NGROK_URL"
else
    echo "PiCron is running on http://localhost:8080"
    echo "ngrok may still be starting — check with: curl -s http://localhost:4040/api/tunnels"
fi

echo ""
echo "Login with: $ADMIN_USER / <your password>"
echo "JWT secret: $JWT_SECRET"
echo ""
echo "Save these somewhere safe. To check status:"
echo "  sudo systemctl status picron"
echo "  sudo systemctl status ngrok"
