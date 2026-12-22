# seed remote for iOS

a native SwiftUI client for iPhone and iPad on iOS 17 or later. it connects directly to seedctl over TLS 1.3 with a client certificate. no tracker cookies or rTorrent SCGI access are needed on the phone.

## prepare seedctl

1. use a hostname that resolves from the phone and matches the server certificate's subject alternative name. use a VPN or another trusted route to seedctl if the seed host filters incoming IPs. keep the IP allowlist in place.
2. check the server certificate. older versions of this project issued ten-year server certificates, which exceed [Apple's 825-day limit](https://support.apple.com/en-us/103769). run these commands from the checkout containing your original gitignored `certs/` directory, using the updated scripts. linked worktrees do not inherit that directory.

   ```sh
   openssl x509 -in certs/server.crt -noout -dates
   # only if the certificate is too long-lived or needs renewal
   ./scripts/make-certs.sh seed.example.org --renew-server
   ```

   if the updated code lives in `.worktrees/ios-remote`, stay at the original checkout root and run `.worktrees/ios-remote/scripts/make-certs.sh seed.example.org --renew-server` instead. the pairing script below works the same way.

   renewal replaces the local `certs/server.crt` using the existing CA and server key. back up the old certificate first. use the same hostname as the other clients. the replacement lasts one year.
3. install this revision of seedctl and the renewed server certificate on the seed host. preserve the existing configuration, database, CA certificate and server key. restart seedctl so both changes take effect. deploy this revision **before** issuing phone certificates. older versions lack the restricted phone routes.

## pair a device

1. on the Mac holding the existing CA, create a unique profile with Bash, OpenSSL and jq. substitute your seedctl address and a unique device name. use a strong, unique export password at the prompt.

   ```sh
   ./scripts/pair-ios.sh https://seed.example.org:18443 my-iphone
   ```

   to run the script from a linked worktree, set `CERTS_DIR` to the absolute path of the original `certs` directory. the output goes there too.
2. open [SeedRemote.xcodeproj](SeedRemote.xcodeproj) in Xcode. select the SeedRemote target, choose your team under signing & capabilities and change the bundle identifier if needed. select the phone as the destination and run the app.
3. transfer only `certs/my-iphone.seedctl` privately to Files on the phone. choose **choose device profile** in the app, check the address, enter the export password and tap **connect and save**. allow local network access if prompted. delete both copies of the profile after pairing.

the profile contains the HTTPS address, public CA certificate and password-encrypted PKCS#12 device identity. keep the CA private key on the signing machine. the app stores the profile and password together in a device-only Keychain item accessible while unlocked. server trust is scoped to the supplied CA and hostname. redirects are refused.

## use the app

- **transfers** refreshes every ten seconds while active. search by name, filter by state, or tap a transfer to inspect its path and start or stop it. stopping keeps the files.
- **+** imports a .torrent file up to 8 MiB. choose the rTorrent default or an existing folder under a configured root. **add and start** submits it as a manual enqueue. seedctl computes the info hash and reports duplicates.
- **feeds** searches RSS history, including queued items and matched rules. this view is read-only. use tmweb for tracker-authenticated downloads and classification.
- **connection → forget server** deletes the local pairing. issue a fresh profile before the one-year device certificate expires. forgetting a device does not revoke a copied certificate. seedctl has no per-device revocation list. if a device is compromised, restrict network access and rotate the CA and affected credentials.

## API and verification

seedctl reserves certificate common names beginning with `ios-` for the six routes below. the server withholds tracker links and GUIDs and denies other routes, including restart, export and completion acknowledgement.

| request | purpose |
| --- | --- |
| `GET /v1/transfers` | list progress, rates, state, directories and configured root names |
| `POST /v1/torrents/{hash}/start` | start a transfer |
| `POST /v1/torrents/{hash}/stop` | stop a transfer |
| `POST /v1/import?root=…&sub=…` | upload raw .torrent bytes, optionally to a selected destination |
| `GET /v1/dirs` | browse folders |
| `GET /v1/items` | search and filter feed history |

run the SeedRemote tests with ⌘U in Xcode. from the repository root, run `go test -tags=sqlite_fts5 ./...` and `./scripts/test-server-certs.sh` to check the server and renewal flow.
