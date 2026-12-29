# mailing-label-printer

Finds the mailing label in an image or PDF, drops any surrounding text, and puts
it on the bottom half of a US Letter page for 2-up (8.5 x 5.5) label sheets.
There are two ways to use it:

- **Web page:** `http://<host>:8090`. Drop, paste or choose a file and get the PDF back.
- **Network printer:** "Label Printer" shows up on the LAN. Print to it from any
  app, and the finished sheet goes straight to the real printer. If it doesn't
  show up, add it by address: `ipp://mailing-label-printer.local:8631/ipp/print`,
  or `ipp://<LAN address>:8631/ipp/print` if that name isn't found.

## Requirements

- Linux with Docker. The container uses host networking, which Docker Desktop on
  macOS and Windows doesn't provide in the same way.
- A printer that accepts PDF over IPP, for the network printer.
- US Letter sheets with two 8.5 x 5.5 labels. Other sizes, including A4, aren't
  supported.

## Run

    cp .env.example .env      # set PRINTER_URI and LISTEN_INTERFACE
    docker compose up -d --build

`PRINTER_URI` enables the network printer. `LISTEN_INTERFACE` names the network
interface the web page is served on, for example `eth0`; without it the page is
reachable only from the machine itself. `<host>` in this README is any name or
address of the machine on that interface.

If the host has a firewall, allow the ports (and mDNS, UDP 5353, for discovery).
With ufw, replacing the interface and subnet with your own:

    sudo ufw allow in on <interface> to any port 8090 proto tcp
    sudo ufw allow from <LAN subnet> to any port 8631 proto tcp
    sudo ufw allow from <LAN subnet> to any port 5353 proto udp

## Optional: access over a VPN such as Tailscale

The web page has no login, so one way to keep it private is to serve it on a VPN
interface instead of the LAN. Any interface works; with Tailscale:

    LISTEN_INTERFACE=tailscale0

The web page waits until that interface has an address.

The printer is then also served on that interface, but it is only announced on
the LAN. From a VPN device, add it by address: `ipp://<host>:8631/ipp/print`.
With ufw:

    sudo ufw allow in on tailscale0 to any port 8090,8631 proto tcp

## Behaviour to know about

- Settings are described in `.env.example`.
- In a multi-page PDF, each page that clearly holds a label becomes one sheet.
  Other pages are skipped. Only one label is taken from each page.
- Labels are scaled to fill the half sheet and printed in grayscale.
- If the real printer is offline, a print job waits up to 10 minutes.
- Waiting print jobs are held in memory. They are lost if the container restarts.
- `PRINTER_TRAY` defaults to `auto`. Set it to the tray that holds the label
  sheets if the printer picks the wrong one.
- Jobs ask the printer for `labels` media. Set `PRINTER_MEDIA_TYPE=none` if the
  printer rejects that.

## Formats and limits

- The web page takes PDF, PNG, JPG, GIF, WebP, TIFF and BMP files.
- The printer takes PDF, JPEG, PNG, Apple Raster (URF) and PWG Raster jobs.
- A file or print job can be up to 40 MB, 20 pages, and 50 megapixels per image
  or raster page.
- Up to 10 print jobs can wait at once. More are refused until one finishes.
- A print job can ask for up to 10 copies.
- A conversion that takes longer than 2 minutes is stopped.

## Security

This is meant for a home or other trusted network.

- Neither the web page nor the printer has a login. Anyone on the LAN can print
  labels, and anyone who can reach `LISTEN_INTERFACE` can use the web page and
  the printer.
- Anyone who can reach the printer can also list and cancel other people's jobs,
  including their job names and user names.
- Anyone who can reach the printer can fill its queue of 10 jobs, which stops
  others printing until those jobs finish or expire.
- The service limits how much it reads and how many connections it takes, but
  a device on the network may still be able to exhaust its memory and stop it.
- Requests aren't checked for where they come from. A malicious web page opened
  by someone on the network could reach the web page and the printer through
  that person's browser (DNS rebinding).
- Nothing is encrypted. Labels, with their names and addresses, cross the
  network in the clear, both to this service and on to the real printer.
- If `PRINTER_URI` uses a `.local` name, any device on the LAN that answers to
  that name receives the labels. Use the printer's IP address to avoid this.

To report a vulnerability, see `SECURITY.md`.

## API

    curl -F label=@label.pdf http://<host>:8090/convert -o out.pdf

## Test

    docker run --rm -v "$PWD":/src -w /src golang:1.27-alpine go test ./...

## License

MIT. See `LICENSE`. The licences of the software it is built from are in
`THIRD_PARTY_NOTICES`.
