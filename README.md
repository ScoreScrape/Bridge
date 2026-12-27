# bridge
The ScoreScrape Bridge software, used to connect your scoreboard directly to ScoreScrape.

## Linking the app to a bridge

Choose **Link with ScoreScrape** in the app. Your browser opens to scorescrape.io: sign in, check that the page shows the same code as the app, choose a bridge (if you have more than one) and approve. The app finishes linking by itself. Typing a Bridge ID by hand is still possible under Settings.

Docker and the command line have no window, so they keep using `BRIDGE_ID`.

## Diagnostics

About once a minute the app sends a small report that the Device page in your dashboard shows: the app's version and operating system, how much memory it uses, the serial port's name and speed, how much scoreboard data it has relayed, and the state of its connection. It never includes your computer's name, your username, addresses, other programs or the list of ports.

Turn it off under Settings, or with `BRIDGE_VITALS=false` in Docker.

## Environment variables

| Variable | Meaning |
| --- | --- |
| `BRIDGE_ID` | The bridge to report as (Docker and command line). |
| `BRIDGE_GUI` | `false` runs without a window. |
| `BRIDGE_VITALS` | `false` turns the diagnostics report off (Docker and command line). |
| `BRIDGE_API_URL` | Use another ScoreScrape API, such as the development one. |
