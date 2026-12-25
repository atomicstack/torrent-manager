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

4. deploy the matching tmweb image on the cluster. it makes an outbound mTLS request to seedctl and waits for RSS picks. keep the tracker cookies in tmweb. no inbound cluster port is required. when using versioned image tags, set the deployment image to the imported tag on each rollout.

## install and pair

1. open [SeedRemote.xcodeproj](SeedRemote.xcodeproj) in Xcode. choose your team under signing & capabilities. set the target's `SEEDCTL_HOST` build setting to the exact lowercase DNS hostname without scheme, path or port for both configurations. build and run on your phone. the [host-specific ATS exception](https://developer.apple.com/documentation/bundleresources/information-property-list/nsexceptionallowsinsecurehttploads) permits private CA verification for this host. the app requires HTTPS, TLS 1.3, the supplied CA and a valid hostname, and refuses redirects.
2. with the phone unlocked and paired to Xcode, run the following from the Mac holding the existing CA. use a unique device name and substitute the physical iPhone identifier from the first command.

   ```sh
   xcrun devicectl list devices
   ./scripts/pair-ios.sh https://seed.example.org:18443 my-iphone DEVICE_ID
   ```

   direct pairing uses the default `com.atomicstack.SeedRemote` bundle identifier. the script generates a random password, copies the device identity and password together into the app's private cache through Xcode, and launches the app. the app removes the temporary file when it reads it and saves the pairing in a device-only Keychain item accessible while unlocked. it leaves any existing pairing in place. keep the CA private key on the Mac.
3. for manual pairing, omit the device identifier. enter a unique export password, privately transfer only `certs/my-iphone.seedctl` to Files on the phone and select **choose device profile**. verify the address, enter the password and tap **connect and save**. delete the exported files after pairing.

both paths use Bash, OpenSSL and jq. set `CERTS_DIR` to the original checkout's absolute `certs` directory when running from a linked worktree.

## use the app

- **transfers** receives live changes while the tab is active. a bar under the rate summary shows seed host disk space, refreshed once a minute. it turns orange below 100 GiB free and red below 25 GiB, and hides when seedctl has no recent reading. it reconnects with a fresh snapshot after interruptions. pull down to reconnect manually. search by name, filter by state, use the sort menu opposite the status filter for **activity**, **name** or **date added** (newest first), or tap a transfer to inspect its path and start or stop it. the sort choice persists. date added uses rTorrent’s addtime field with its start timestamp as a fallback. stopping keeps the files.
- **+** imports a .torrent file up to 8 MiB. choose the rTorrent default or an existing folder under a configured root. **add and start** submits it as a manual enqueue. seedctl computes the info hash and reports duplicates.
- **feeds** searches RSS history, including queued items and matched rules. tap **all sources** to search and filter by source URL or named feed. the picker omits query strings, credentials and unrecognized URL paths. source filters apply before pagination and combine with search and queue state. use **sort by** to switch from relevance to **date published** (newest first). without a search, the default is **first seen**. the choice persists. entries with no publication date use their first-seen time and are labeled accordingly. older entries gain publication dates when tmgr sees them again in a feed.
- swipe left on a release or open it and tap **enqueue**. review the suggested destination and tap **add and start**. tmweb fetches the .torrent from the configured HTTPS feed origin. cross-origin links and redirects are refused. if tmweb is unavailable, retry when it is back online. no pending download is retained for later execution.
- **connection → forget server** deletes the local pairing. issue a fresh profile before the one-year device certificate expires. forgetting a device does not revoke a copied certificate. seedctl has no per-device revocation list. if a device is compromised, restrict network access and rotate the CA and affected credentials.

## API and verification

seedctl reserves certificate common names beginning with `ios-` for the ten routes below. the server withholds tracker links and GUIDs and denies other routes, including restart, export and completion acknowledgement.

| request | purpose |
| --- | --- |
| `GET /v1/transfers/stream` | live snapshot, changes and removals over server-sent events |
| `GET /v1/transfers` | list progress, rates, state, directories and configured root names |
| `POST /v1/torrents/{hash}/start` | start a transfer |
| `POST /v1/torrents/{hash}/stop` | stop a transfer |
| `POST /v1/import?root=…&sub=…` | upload raw .torrent bytes, optionally to a selected destination |
| `GET /v1/dirs` | browse folders |
| `GET /v1/disk` | seed host disk size, free space and sample time |
| `GET /v1/items` | filter with `source` and `feed`, sort with `sort_field=published_at&sort_dir=desc` |
| `POST /v1/items/{id}/layout` | preview the wrapper name, single-file flag and up to 30 file paths without enqueueing |
| `POST /v1/items/{id}/enqueue` | fetch and enqueue a stored release with optional `root` and `sub` |

run the SeedRemote tests with ⌘U in Xcode. from the repository root, run `go test -tags=sqlite_fts5 ./...` and `./scripts/test-server-certs.sh` to check the server and renewal flow.

## automatic RSS destinations

deploy seedctl first, then tmweb. tmweb publishes the feed categories and show folder overrides to seedctl on its outbound fetch connection. no AI account or extra service is required for the iOS app.

- **movies** selects the movies root directly. other unrecognized feeds leave the picker manual.
- **TV** uses a matched watchlist folder when available. otherwise the app asks the [on-device Foundation Models framework](https://developer.apple.com/documentation/foundationmodels/generating-content-and-performing-tasks-with-foundation-models) for the show and season. this requires iOS 26 or later and an available Apple Intelligence model. if unavailable, the app recognizes common release names locally and leaves uncertain choices editable. the phone never calls Claude.
- the phone checks existing TV folders and keeps their spelling. for a new show, use lowercase letters, digits, dots and hyphens. a single episode such as `Example.Show.S03E02` normally goes to `tv/example.show/season3`. seasons already wrapped in the torrent and multi-season packs go under the show folder. leave the season field blank to omit it.
- opening a TV release fetches the .torrent through tmweb to inspect its layout. seedctl keeps the most recent preview for reuse for up to five minutes. no files start downloading and no folders are created until **add and start**. edit the show and season or choose **browse existing folders** to override. only TV feed enqueues with `create=1` can request a new show or season folder under the configured TV root.
- with older services, the app recognizes standalone `movies` and `tv` words in feed names and selects existing directories. file layout previews and new folder creation require both service updates.

## live transfer updates

deploy the matching seedctl before updating the app. each authenticated connection to `GET /v1/transfers/stream` gets one JSON snapshot with `roots` and `transfers`. subsequent SSE messages contain only changed or new rows in `transfers` and, when needed, a list of hashes in `removed`. reconnecting starts a fresh snapshot. idle connections receive a heartbeat every ten seconds. the separate tmnotify completion stream and its acknowledgements are unchanged.

on Linux with seedctl and rTorrent running as the same user, enable native lifecycle events by creating a private marker on the seed host before connecting the first viewer.

```sh
(umask 077 && touch "$HOME/etc/seedctl/transfer.events")
```

seedctl watches the marker with inotify and registers a `seedctl_live` key on rTorrent’s `event.download.finished`, `inserted_new`, `paused`, `resumed` and `erased` events. each hook appends a single 1 and a newline to the marker. no torrent details go into the file. the hooks last until rTorrent exits and are checked again when the first viewer connects. no changes to ruTorrent or the rTorrent startup file are required.

progress and rates have no corresponding event. while any viewer is connected, seedctl shares one rTorrent read every three seconds across viewers. this also catches missed events and works on hosts without hooks. the last disconnect stops the live reader.
