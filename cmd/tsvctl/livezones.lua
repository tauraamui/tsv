-- tsvctl live's mpv script: draws the camera's zones over the picture, and
-- keeps playback a steady distance behind the live edge. Options (from
-- --script-opts): tsvzones-file, the camera's zones.json, read again
-- whenever it changes, and tsvzones-show (yes/no). Press z to show or hide
-- the zones.
local mp = require "mp"
local utils = require "mp.utils"

local opts = { file = "", show = "yes" }
require("mp.options").read_options(opts, "tsvzones")

local ov = mp.create_osd_overlay("ass-events")
local zones, mtime, show = {}, nil, opts.show == "yes"

-- load reads the zones file if it changed since last time.
local function load()
  local info = opts.file ~= "" and utils.file_info(opts.file)
  if not info then
    local had = #zones > 0
    zones, mtime = {}, nil
    return had
  end
  if info.mtime == mtime then return false end
  mtime = info.mtime
  local f = io.open(opts.file)
  if not f then return false end
  local j = utils.parse_json(f:read("*a"))
  f:close()
  zones = (j and j.zones) or {}
  return true
end

-- bgr turns "#rrggbb" into ASS's BBGGRR.
local function bgr(hex)
  hex = (hex or ""):gsub("#", "")
  if #hex ~= 6 then hex = "ffd200" end
  return hex:sub(5, 6) .. hex:sub(3, 4) .. hex:sub(1, 2)
end

local function draw()
  local d = mp.get_property_native("osd-dimensions")
  if not show or not d or d.w == 0 then ov:remove() return end
  local vw, vh = d.w - d.ml - d.mr, d.h - d.mt - d.mb
  if vw <= 0 or vh <= 0 then ov:remove() return end
  local fs = math.max(14, math.floor(d.h / 45))
  local out = {}
  for _, z in ipairs(zones) do
    local pts, lx, ly = {}, nil, nil
    for i, p in ipairs(z.poly or {}) do
      local x, y = d.ml + p[1] * vw, d.mt + p[2] * vh
      pts[#pts + 1] = string.format("%s%d %d", i == 1 and "m " or (i == 2 and "l " or ""), x, y)
      if not ly or y < ly then lx, ly = x, y end
    end
    if #pts > 2 then
      local c = bgr(z.color)
      -- Outline only; an ignored zone is fainter.
      out[#out + 1] = string.format("{\\an7\\pos(0,0)\\bord%d\\shad0\\1a&HFF&\\3c&H%s&\\3a&H%s&\\p1}%s{\\p0}",
        math.max(2, math.floor(d.h / 400)), c, z.ignore and "A0" or "30", table.concat(pts, " "))
      out[#out + 1] = string.format("{\\an1\\pos(%d,%d)\\fs%d\\bord2\\shad0\\1c&HFFFFFF&\\3c&H000000&\\1a&H%s&}%s%s",
        lx + 4, math.max(ly - 4, fs), fs, z.ignore and "60" or "00", z.name or "", z.ignore and " (ignored)" or "")
    end
  end
  ov.res_x, ov.res_y = d.w, d.h
  ov.data = table.concat(out, "\n")
  ov:update()
end

load()
mp.observe_property("osd-dimensions", "native", draw)
mp.add_periodic_timer(5, function() if load() then draw() end end)
mp.add_key_binding("z", "toggle-zones", function()
  show = not show
  mp.osd_message(show and "Zones shown" or "Zones hidden")
  draw()
end)

-- The camera sends frames in uneven bursts. mpv waits for about a second
-- of them before it starts (see tsvctl's --cache-pause-wait); after that,
-- run a little fast whenever more than LAG+0.8 s has piled up (after a
-- stall, say), so the picture never drifts far behind the live edge.
-- Far behind (paused, or the window could not draw while the screen was
-- locked) is too far to run off at 1.1x: open the stream afresh, which
-- starts at the newest keyframe.
local LAG, REOPEN = 1.2, 8
mp.add_periodic_timer(0.5, function()
  local ahead = mp.get_property_number("demuxer-cache-duration")
  if not ahead then return end
  if ahead > REOPEN and not mp.get_property_bool("pause") then
    mp.msg.info(string.format("%.0f s behind live: reopening", ahead))
    mp.set_property_number("speed", 1)
    mp.commandv("loadfile", mp.get_property("path"), "replace")
    return
  end
  local speed = mp.get_property_number("speed", 1)
  if ahead > LAG + 0.8 and speed == 1 then
    mp.set_property_number("speed", 1.1)
  elseif ahead < LAG + 0.2 and speed ~= 1 then
    mp.set_property_number("speed", 1)
  end
end)
