# Local football samples

These historical snapshots cover Bundesliga 2024/25 matchday 1 (OpenLigaDB, ODbL, https://www.openligadb.de/lizenz) and Argentina–Australia at the 2022 World Cup (Hudl StatsBomb Open Data, https://github.com/hudl/open-data). Source URLs and the event mapping are in import.mjs. To refresh from the public feeds, run `node testdata/open-sources/import.mjs` from go-backend. The tests read the saved sample offline.

With go-backend as the working directory, run the replay and scoring checks:

```powershell
go test -run '^TestOpenFootballSamples$' -count=1 .
```

For the local preview, run in a dedicated PowerShell window from go-backend:

```powershell
$env:SCORETRACK_SAMPLE_PORT='18083'
go test -run '^TestOpenFootballSamples$' -count=1 -v -timeout 30m .
```

In a second window from livescore-web:

```powershell
$env:BACKEND_URL='http://127.0.0.1:18083'
$env:NEXT_PUBLIC_API_URL='http://127.0.0.1:18083/api'
$env:NEXT_PUBLIC_WS_URL='ws://127.0.0.1:18083/ws/live'
node node_modules/next/dist/bin/next dev --webpack -H 127.0.0.1 -p 13017
```

Visit http://127.0.0.1:13017/?date=20240824 or http://127.0.0.1:13017/match/3869151. The sample API serves the original Bangkok dates and final results. The replay controller sends archived score frames over the local live hub. HTTP archive responses remain final throughout replay.

In a third window from livescore-web, run `node scripts/check-open-samples.mjs`. Set SAMPLE_CHROME to the Chrome executable when using a system browser. The isolated Playwright context blocks external HTTP requests and bypasses the deployment CSP to allow the local dev bundle and local WebSocket. Prediction history uses two local test picks. The test does not send device notifications. Stop the preview processes with Ctrl+C.
