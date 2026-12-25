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
    See: the tab reloads once after a few failed reconnects. After the
    reload there are no `/-/live` sockets in the Network tab; streams use
    plain EventSource. A new tab has no `/-/live` socket at all.

11. **Laptop sleep.** Suspend the laptop for a few minutes with a canvas
    open, then wake it.
    See: the views are current again within a few seconds, no reload.

12. **Owner made member.** Keep the org canvas open as an owner, and make
    that user a member from the second browser.
    See: the owner only cards are gone within about 5 s, no loop.

## Results

| Screen | Live | After a drop | Note |
|---|---|---|---|
