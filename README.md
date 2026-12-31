# spotify transfer

Copies a Spotify library to another account: playlists (order, descriptions, custom covers), liked songs in the same order, albums, artists, podcasts, episodes and audiobooks.

Use it in your browser at [keys.crowned.tools/transfer-spotify-account](https://keys.crowned.tools/transfer-spotify-account), or get the Windows app from the [releases page](https://github.com/crownedtools/downloads/releases).

The old account is only ever read, and nothing is deleted from either one. You can stop at any point and it carries on from there.

## Setup, once

Spotify makes everyone use their own free key, and the account that makes it needs Premium.

1. Open the [Spotify developer dashboard](https://developer.spotify.com/dashboard) and press **Create app**. Any name and description will do.
2. Tick **Web API** and add the redirect URI:
   - Windows app: `http://127.0.0.1:8888/callback`
   - Website: `https://keys.crowned.tools/transfer-spotify-account`
3. Under **User Management**, add your other account's name and email.
4. Copy the client ID into the tool, then log in to both accounts.

## Good to know

- 2,000 liked songs take about 45 minutes. They're added one at a time because Spotify sorts them by when they were added.
- Playlist folders, files on your computer and mixes Spotify makes for one person can't be copied.
- Playlists made by other people get followed, not copied.
- Sign-ins stay on your device. The website keeps them in the browser tab, the app encrypts them with your Windows login.

## Building

Windows app: `sh build.sh`, with Go and Python 3. The website version is the single file `web/index.html`.

`CHAOS=1 mock/test.sh` runs a full copy against a fake Spotify that drops replies and hits limits on purpose.

Not affiliated with Spotify.
