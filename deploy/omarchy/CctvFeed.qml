// Lock screen for the TV: the live CCTV feed from tsvweb (`tsvctl serve` on
// 127.0.0.1:8484, the recording as fMP4, no camera credentials needed here),
// with the camera's zones drawn over it (from tsvweb's /api/zones, re-read
// every 30 s, so edits in the web page show up) and a small clock. The lock-explorer Service.qml is patched locally to use
// this design (id my-cctvfeed) on the TV only, and to leave the TV lit when it
// blanks the other displays. See ~/.local/bin/live-cctv for the unlocked side.
import QtQuick
import QtMultimedia
import qs.Commons
import qs.Commons as Commons
import "../plugins/io.github.sirjul1337.lock-explorer/designs"

DesignBase {
  id: lock
  inputItem: input

  property string feedUrl: "http://127.0.0.1:8484/live?cam=cam1"
  property string zonesUrl: "http://127.0.0.1:8484/api/zones?cam=cam1"
  property var zones: []

  // The player is only built while the lock surface is actually mapped, so the
  // explorer and the unmapped lock surface don't keep a stream open.
  readonly property bool mapped: visible && Window.window !== null && Window.window.visible
  property bool reconnecting: false

  Rectangle { anchors.fill: parent; color: "black" }

  Loader {
    id: feed
    anchors.fill: parent
    active: lock.mapped && !lock.reconnecting
    sourceComponent: Item {
      readonly property bool showing: player.hasVideo && player.playbackState === MediaPlayer.PlayingState
      MediaPlayer {
        id: player
        source: lock.feedUrl
        videoOutput: output
        onErrorOccurred: function(error, errorString) {
          console.warn("cctv lock: feed error", errorString)
          lock.reconnect()
        }
        // The live stream never ends on its own: an end means tsvweb or the
        // recorder went away, so start over.
        onMediaStatusChanged: if (mediaStatus === MediaPlayer.EndOfMedia) lock.reconnect()
        Component.onCompleted: play()
      }
      VideoOutput {
        id: output
        anchors.fill: parent
        fillMode: VideoOutput.PreserveAspectFit
      }
      // Zones, in the picture's 0-1 coordinates, over the rectangle the
      // video is drawn in (contentRect, inside the letterbox bars). As in
      // the web page: outlined in the zone's colour, ignored ones dashed.
      Canvas {
        id: zoneCanvas
        x: output.contentRect.x
        y: output.contentRect.y
        width: output.contentRect.width
        height: output.contentRect.height
        visible: showing && lock.zones.length > 0
        onWidthChanged: requestPaint()
        onHeightChanged: requestPaint()
        Connections {
          target: lock
          function onZonesChanged() { zoneCanvas.requestPaint() }
        }
        onPaint: {
          const ctx = getContext("2d")
          ctx.reset()
          if (width <= 0 || height <= 0) return
          const lw = Math.max(2, Math.round(height / 360))
          const fs = Math.max(14, Math.round(height / 45))
          ctx.lineJoin = "round"
          ctx.font = "600 " + fs + "px sans-serif"
          for (const z of lock.zones) {
            const pts = z.poly || []
            if (pts.length < 3) continue
            const col = z.color || "#ffd200"
            ctx.globalAlpha = z.ignore ? 0.55 : 0.9
            ctx.beginPath()
            let tx = 0, ty = Infinity
            for (let i = 0; i < pts.length; i++) {
              const x = pts[i][0] * width, y = pts[i][1] * height
              if (i === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y)
              if (y < ty) { tx = x; ty = y }
            }
            ctx.closePath()
            if (ctx.setLineDash) ctx.setLineDash(z.ignore ? [lw * 4, lw * 3] : [])
            ctx.lineWidth = lw
            ctx.strokeStyle = col
            ctx.stroke()
            if (ctx.setLineDash) ctx.setLineDash([])
            const label = z.name + (z.ignore ? " (ignored)" : "")
            const lx = Math.min(tx + 4, width - ctx.measureText(label).width - 4)
            const ly = Math.max(ty - 6, fs + 2)
            ctx.lineWidth = 4
            ctx.strokeStyle = "rgba(0,0,0,0.75)"
            ctx.strokeText(label, lx, ly)
            ctx.fillStyle = "white"
            ctx.fillText(label, lx, ly)
          }
        }
      }
    }
  }

  function loadZones() {
    const xhr = new XMLHttpRequest()
    xhr.onreadystatechange = function() {
      if (xhr.readyState !== XMLHttpRequest.DONE || xhr.status !== 200) return
      try {
        const zs = JSON.parse(xhr.responseText).zones || []
        if (JSON.stringify(zs) !== JSON.stringify(lock.zones)) lock.zones = zs
      } catch (e) {
        console.warn("cctv lock: zones:", e)
      }
    }
    xhr.open("GET", lock.zonesUrl)
    xhr.send()
  }

  Timer {
    interval: 30000
    repeat: true
    running: lock.mapped
    triggeredOnStart: true
    onTriggered: lock.loadZones()
  }

  function reconnect() {
    if (reconnecting) return
    reconnecting = true
    retryTimer.restart()
  }

  Timer {
    id: retryTimer
    interval: 5000
    onTriggered: lock.reconnecting = false
  }

  Text {
    anchors.centerIn: parent
    visible: !(feed.item && feed.item.showing)
    text: lock.reconnecting ? "CCTV feed lost, reconnecting…" : "Connecting to CCTV…"
    color: lock.withAlpha(Commons.Color.lock.text, 0.6)
    font.family: Style.font.family
    font.pixelSize: Style.font.heading
  }

  // Typing on this screen still goes to the password, as on the stock
  // companion screens.
  MouseArea {
    anchors.fill: parent
    hoverEnabled: true
    onClicked: { lock.wakeRequested(); lock.forcePasswordFocus() }
    onPositionChanged: lock.wakeRequested()
  }

  LockInput {
    id: input
    lock: lock
    width: 1; height: 1
    opacity: 0
  }

  Rectangle {
    anchors { right: parent.right; bottom: parent.bottom; margins: 24 }
    width: clockRow.width + 28
    height: clockRow.height + 16
    radius: 10
    color: Qt.rgba(0, 0, 0, 0.45)
    Row {
      id: clockRow
      anchors.centerIn: parent
      spacing: 10
      Text {
        text: lock.clock("HH:mm")
        color: Commons.Color.lock.text
        font.family: Style.font.family
        font.pixelSize: Style.font.heading
        font.weight: Font.DemiBold
      }
      Text {
        anchors.baseline: parent.children[0].baseline
        text: "󰌾"
        color: lock.withAlpha(Commons.Color.lock.text, 0.6)
        font.family: Style.font.family
        font.pixelSize: Style.font.heading
      }
    }
  }
}
