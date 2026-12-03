# PTT Server - Deployment Guide

Quick guide to deploy PTT Server on your Ubuntu Server VM.

## Step 1: Copy Files to Server

From your Mac, copy the entire PTTServer directory to your Ubuntu server:

```bash
# Replace with your server details
scp -r /path/to/PTTServer user@your-ubuntu-server:/home/user/
```

## Step 2: Install Go on Ubuntu Server

`sudo ./install.sh` (see README.md) installs a suitable Go by itself and does the
remaining steps. By hand: install at least the Go version on the `toolchain` line of
`go.mod` from https://go.dev/dl/ (distribution packages such as `golang-go` on Ubuntu 22.04
or Debian 12 are too old), then:

```bash
ssh user@your-ubuntu-server

# Verify installation
go version
```

## Step 3: Build the Server

```bash
cd PTTServer

# Run the build script
./build.sh

# Or build manually
go mod download
go build -o ptt-server
```

## Step 4: Test the Server

Run the server to make sure it works:

```bash
./ptt-server
```

You should see:
```
=== PTT Server Starting ===
PTT Port: 5000
Web GUI: http://localhost:8080
Max Clients: 1000
Max Channels: 100
PTT server listening on UDP port 5000
Web GUI server starting on http://localhost:8080
```

Press `Ctrl+C` to stop it.

## Step 5: Set Up as a System Service

Create the systemd service file:

```bash
sudo nano /etc/systemd/system/ptt-server.service
```

Paste this content (update paths if needed):

```ini
[Unit]
Description=PTT Relay Server
After=network.target

[Service]
Type=simple
User=YOUR_USERNAME
WorkingDirectory=/home/YOUR_USERNAME/PTTServer
ExecStart=/home/YOUR_USERNAME/PTTServer/ptt-server
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

**Replace YOUR_USERNAME with your actual username!**

Enable and start the service:

```bash
sudo systemctl daemon-reload
sudo systemctl enable ptt-server
sudo systemctl start ptt-server
```

Check status:

```bash
sudo systemctl status ptt-server
```

View logs:

```bash
journalctl -u ptt-server -f
```

## Step 6: Configure Firewall

Open UDP 5000 to everyone (phones) and the dashboard to your own networks only:

```bash
# If using UFW
sudo ufw allow 5000/udp comment 'PTT Server'
sudo ufw allow from 192.168.0.0/16 to any port 8080 proto tcp comment 'PTT Dashboard (LAN)'

# If using iptables
sudo iptables -A INPUT -p udp --dport 5000 -j ACCEPT
sudo iptables -A INPUT -p tcp -s 192.168.0.0/16 --dport 8080 -j ACCEPT
sudo iptables-save | sudo tee /etc/iptables/rules.v4
```

Never port-forward the dashboard to the internet; use a VPN or an address
allow-list. [docs/HARDENING.md](docs/HARDENING.md) has rules with a per-source
UDP rate limit and the full operator checklist.

## Step 7: Access the Dashboard

From your web browser, navigate to:

```
https://YOUR_SERVER_IP:8080
```

(`http://` if you did not turn on HTTPS; a new `install.sh` install uses the
server's own self-signed certificate: compare the fingerprint it printed with
the one your browser shows.) You should see the PTT Server dashboard!

## Step 8: Update Android App (Future)

To use the server with your Android app, you'll need to modify the app to:

1. Connect to your server IP instead of using multicast
2. Send JOIN packets when connecting
3. Send HEARTBEAT packets periodically
4. Route all audio/text through the server

This will require updating the Android app code.

## Troubleshooting

### Server won't start

Check logs:
```bash
journalctl -u ptt-server -n 50
```

### Can't access dashboard

1. Check if service is running: `sudo systemctl status ptt-server`
2. Check if port is open: `sudo ufw status`
3. Try accessing from server itself: `curl http://localhost:8080`

### Firewall issues

Check if ports are open:
```bash
sudo netstat -tulpn | grep 5000
sudo netstat -tulpn | grep 8080
```

## Server Management Commands

```bash
# Start server
sudo systemctl start ptt-server

# Stop server
sudo systemctl stop ptt-server

# Restart server
sudo systemctl restart ptt-server

# View status
sudo systemctl status ptt-server

# View logs (live)
journalctl -u ptt-server -f

# View last 100 log lines
journalctl -u ptt-server -n 100
```

## Next Steps

1. **Test the server** - Verify dashboard is accessible
2. **Monitor logs** - Watch for any errors
3. **Plan Android app updates** - To support server mode
4. **Harden it** - work through [docs/HARDENING.md](docs/HARDENING.md) before the server faces the internet: firewall with a UDP rate limit, the dashboard on HTTPS and reachable only over a VPN or from allowed addresses, the systemd sandbox, encrypted off-site backups

---

For detailed information, see [README.md](README.md)
