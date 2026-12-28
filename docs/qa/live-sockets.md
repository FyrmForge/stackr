# Live sockets: manual check

How to check the live WebSockets by hand. Run it on a panel built from
this branch. Use two browsers (or one normal and one private window) and
an admin account. Keep DevTools open on the Network tab, filter `WS`, to
see the sockets: `/-/live/ui?v=1` for the page's streams and
`/-/live/logs?v=1` for log views.

Each step says what to do, then what you should see.

1. **Ten tabs.** Open the panel in ten tabs on the same env canvas.
   See: ten `/-/live/ui` sockets, one per tab. Every tab shows a change
   made in another tab within a read or two.

2. **Panel restart.** Restart the panel with a live tab open.
   See: the socket comes back and the tab shows current state. No reload.
   Views that mark themselves (the admin Update drawer) show
   "Reconnecting..." until it is back. Other views just catch up.

3. **Proxy route change.** Change a domain or route on a tile, so Caddy
   gets a new config. The config push may cut open sockets.
   See: nothing, or a dropped socket that is back within a second. No
   reload, no message, typed text stays. A push that changes no route
   keeps the sockets.

4. **Sign out.** Sign out in tab A. Tab B is the same browser, so it
   shares the session.
   See: tab B goes to the login page within about 5 s.

5. **Removed access.** Online: remove the second user's membership in
   the org while their tab is open.
   See: that tab reloads once within about 5 s. It does not loop. One
   update already on its way when access ends may still arrive.

6. **Removed access, offline.** Take the viewer's tab offline, remove
   their access, then put it back online.
   See: one reload when the tab is back. No reload while offline.

7. **Deleted app with typed text.** Open an app's Settings, type in a
   field without saving, and delete the app from the second browser.
   See: the bar "This page is out of date." with a Reload button. The
   page does not reload, and the typed text stays. Press Reload to leave.

8. **Log flood.** Open the log tab of a container that prints thousands
   of lines a second. Keep the env canvas open in a second tab.
   See: a row "N lines skipped." in the log, the page stays responsive,
   and the canvas keeps updating.

9. **Offline resume.** Open a log tab on a container that prints steadily.
   Set DevTools to offline for about 20 s, then back to online.
   See: no reload while offline. After it is back, the
   log continues with no line shown twice. Lines printed while offline
   appear, up to the amount the log view keeps. A run log empties the
   pane and shows the fresh tail instead. A redeploy ends the open log: it
   follows one container.

10. **STACKR_LIVE=sse.** Open a tab, then restart the panel with
    `STACKR_LIVE=sse` in its environment.
    See: after a few failed reconnects the tab goes on with plain
    EventSource, without a reload. A new tab has no `/-/live` socket at all.

11. **Laptop sleep.** Suspend the laptop for a few minutes with a canvas
    open, then wake it.
    See: the views are current again within a few seconds, no reload.

12. **Owner made member.** Keep the org canvas open as an owner, and make
    that user a member from the second browser.
    See: the owner only cards are gone within about 5 s, no loop.

## Results

Walked 25-12 on a fake Docker host and 26-12 on a test VM with real Docker,
Caddy with TLS and a worker node. "Live" is a change made elsewhere that
arrives, "after a drop" the state once the socket is back.

| Screen | Live | After a drop | Note |
|---|---|---|---|
| Canvas | yes | yes | |
| Cluster map | yes | yes | release changes not tried |
| Problem banner | yes | yes | |
| Overview | yes | yes | |
| Connectors | yes | yes | |
| Node address, address changes | yes | yes | |
| App drawer | yes | yes | own Stop and Start too |
| Database drawer | yes | yes | |
| Job status | yes | yes | |
| Logs | yes | yes | with Follow off no line lost or doubled over 20 and 60 s offline, see the limits |
| Terminal | yes | starts anew | real shells on the controller and a worker |
| Slice drawer | yes | not tried | |
| Metrics | yes | not tried | |
| Outside connector | yes | not tried | |
| Move progress | yes | yes | no Postgres move |
| Tailscale | setup and errors | not tried | the test VM cannot join a tailnet |

## Known limits

- A tab that was suspended can connect twice when it wakes.
- A log resumed after more than 5,000 lines can miss lines that share the
  time stamp it left off at, without the "Some lines may be missing here."
  row.
- A line can be missing when the connection drops while normal and error
  output arrive out of order.
- With Follow on and no search typed, an open log is no better after a drop
  than in v0.8.65: the drawer draws itself again and the log starts anew with
  its last 200 lines. At 20 lines a second a cut of 20 s lost 230 lines on
  screen and one of 60 s 1,038 (v0.8.65: 215 and 985). The row "Some lines
  may be missing here." now says so.
- That row and "N lines skipped." stay visible under a search or a level: a
  narrow search in a noisy log shows runs of "N lines skipped." rows.
- A deploy that changes a route drops every socket: live views are back
  within about 1.5 s, but an open terminal of any app ends with
  "[disconnected]", as before the sockets.
- With `STACKR_LIVE=sse` a busy log can freeze its tab.
- A tab that falls back to EventSource keeps only the last 200 lines of an
  open log.
- From about 20,000 lines a second an open log runs 6 to 10 seconds behind,
  at 45,000 up to 37 seconds.
- A user's 41st live connection is refused without a message. The tab
  shows what it loaded and tries again every 30 seconds.
- A canvas update over 8 MiB, about 3,600 apps in one environment, is refused:
  the canvas then loads itself again and again.
- A connector that restarts in a new container during a drop keeps its log
  address, so the panel cannot tell the logs apart: the row "Some lines may be
  missing here." stands above the new container's lines, or is left out when
  Follow is off or a search is typed.
- When only the log connection falls back to event streams, an open log
  starts anew with its last 200 lines, without that row.
- When Docker takes a terminal's start and never answers, the user gets the
  15 second message, but the panel keeps that one connection to Docker until
  it ends.
- When the line to Docker drops before a new shell has said its number, that
  shell can stay behind in the container.
- The hang up of a closed terminal gives up after 30 tries, about a minute: a
  node cut off for longer keeps the shell.
- When Docker takes the hang up's start and never answers, the hang up stops
  there: the shell stays, and the panel keeps that one connection to Docker
  until it ends.
- One view that sends more than the others can delay them: the turn taking
  is not strictly fair.
- Views that wait for room hold their update outside the 2 MiB queue, so one
  user's worst case is about 320 MiB of waiting log rows over 40 connections,
  plus those updates.
- A connection without a session is only refused after the upgrade, and can
  hold its handshake for 3 seconds.
- The log connection stays open 5 seconds after the last log is closed.
- A program that stops reading during a big paste loses its terminal.
- A network that blocks WebSockets and the health check as well gets no
  fallback: the page keeps trying.
- A network that swallows all frames after the connect takes over 3 minutes
  to fall back.
- After a fallback the page stays on EventSource for an hour, also when the
  network would allow WebSockets again. After that the next view it opens
  tries the sockets; views already open stay on EventSource.
- If event streams fail as well after a fallback, open views have nothing
  else to try.
- On a panel stop a terminal whose shell and browser both hang can outlast
  the 6 second wait, so its last log line may be missing.
- When a paste is too big to hold, the terminal says so only once the shell
  is ready.
- After a fallback over plain HTTP the browser's 6 connections per host are
  shared by all tabs: a third tab with live views can hang, as before the
  sockets. Over HTTP/2 this limit does not apply.
- A network that never answers the upgrade takes about 70 seconds to fall
  back. Only an open log says "connecting" meanwhile.
- A terminal has no fallback: a network that blocks WebSockets shows
  "[disconnected]".
