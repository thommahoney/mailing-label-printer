# mailing-label-printer

Finds the mailing label in an image or PDF, drops any surrounding text, and puts
it on the bottom half of a US Letter page for 2-up (8.5 x 5.5) label sheets.
There are two ways to use it:

- **Web page:** `http://<tailscale name>:8090`. Drop, paste or choose a file and get the PDF back.
- **Network printer:** "Label Printer" shows up on the LAN. Print to it from any
  app, and the finished sheet goes straight to the real printer.

## Run

    cp .env.example .env      # set PRINTER_URI to enable the network printer
    docker compose up -d --build

If the host has a firewall, allow the ports (and mDNS, UDP 5353, for discovery). With ufw:

    sudo ufw allow in on tailscale0 to any port 8090,8631 proto tcp
    sudo ufw allow from 192.168.2.0/24 to any port 8631 proto tcp

Over the tailnet the printer isn't discovered automatically. Add it by address:
`ipp://<tailscale name>:8631/ipp/print`.

## Behaviour to know about

- Settings are described in `.env.example`.
- In a multi-page PDF, each page that clearly holds a label becomes one sheet.
  Other pages are skipped. Only one label is taken from each page.
- Labels are scaled to fill the half sheet and printed in grayscale.
- If the real printer is offline, a print job waits up to 10 minutes.
- Neither interface has a login. Anyone on the LAN can print labels, but the web
  page is reachable only over Tailscale.

## API

    curl -F label=@label.pdf http://<tailscale name>:8090/convert -o out.pdf

## Test

    docker run --rm -v "$PWD":/src -w /src golang:1.27-alpine go test ./...
