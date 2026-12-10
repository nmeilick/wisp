-- The built-in launcher: bare `wisp` in a terminal, and `wisp attach`
-- without a session. The list shows the sessions, the ones that need the
-- person first, and the groups with their members indented below them,
-- with a live preview of the selected one below; the viewer shows
-- one session full screen, read-only, with its neighbours a key away.
-- Attaching hands the terminal to an attach until it detaches or ends.
--
-- wisp gives this script alone the `launcher` table, which reaches
-- every session the authorizer lets it see.

local info = launcher.info

local age_ms = 20000      -- slow fallback for AGE column & reconnect; live updates arrive via daemon_event
local preview_ms = 80     -- how long the cursor rests before a preview opens
local overlay_ms = 2500   -- how long the viewer's overlay stays after a switch
local notice_ms = 5000    -- how long a notice stays
local guard_ms = 500      -- x, d, D, and r wait this long after a mode change
local view_ack_ms = 1000  -- the viewer acks a session it showed this long
local double_ms = 400     -- two clicks this close open the viewer (or attach a group)
local min_cols, min_rows = 20, 5
local self_label = "(this terminal)"

local now = launcher.clock

local st = {
  mode = info.only and "view" or "list",
  only = info.only,
  sessions = {},
  groups = {},
  rows = {},           -- what the list shows: {key=, s=} or {key=, g=}
  base = {id = 2, name = 0, state = 5, writer = 0},
  running = 0,
  need = 0,
  failed = 0,
  selected = info.only,
  scroll = 0,
  filter = "",
  filtering = false,
  help = false,
  inspect = nil,       -- session id shown in the inspect modal, or nil
  preview_on = true,
  overlay_until = info.only and now() + overlay_ms or 0,
  overlay_pinned = false,
  notice = nil,
  notice_until = 0,
  prompt = nil,        -- {kind=, id=}
  entry = "",
  offer_force = nil,
  ended_view = nil,
  guard_until = now() + guard_ms,
  settle_until = 0,
  disconnected = false,
  view_since = now(),
  acked = nil,
  mru = {},
  last_click = {key = nil, at = 0},
  start_entries = {},  -- the start file's ids and groups the palette last offered, by pick id
  preview = nil,       -- the session placed, and how
}
if info.last_detached then st.mru[1] = info.last_detached end

local layers = {}

-- ---- text -------------------------------------------------------------

local width = launcher.width

-- `text` cut to `max` cells, ending in "…" where it was cut.
local function cut(text, max)
  if max <= 0 then return "" end
  if width(text) <= max then return text end
  local out, used = {}, 0
  for _, cp in utf8.codes(text, true) do
    local ch = utf8.char(cp)
    local w = width(ch)
    if used + w > max - 1 then break end
    out[#out + 1] = ch
    used = used + w
  end
  return table.concat(out) .. "…"
end

-- A symbol in the person's glyphs, or `fallback` where there is none.
local function icon(name, fallback)
  local s = launcher.icon(name)
  return s ~= "" and s or fallback
end

-- A hint is {key, word, level}; a hint without a key is a word alone.
-- As key caps a hint is the key on a cap, then its word; as text, the
-- key, a space, and the word.
local function hintWidth(h, caps)
  if h[1] == "" then return width(h[2]) end
  return width(h[1]) + (caps and 2 or 1) + width(h[2])
end

-- The hints that fit `room` cells; higher levels go first.
local function fitHints(hints, room, caps)
  local gap = caps and 2 or 3
  local level = 0
  for _, h in ipairs(hints) do level = math.max(level, h[3]) end
  while true do
    local parts, used = {}, 0
    for _, h in ipairs(hints) do
      if h[3] <= level then
        used = used + hintWidth(h, caps) + (#parts > 0 and gap or 0)
        parts[#parts + 1] = h
      end
    end
    if used <= room or level == 0 then return parts end
    level = level - 1
  end
end

local function hintText(parts)
  local out = {}
  for _, h in ipairs(parts) do
    out[#out + 1] = h[1] == "" and h[2] or (h[1] .. " " .. h[2])
  end
  return table.concat(out, "   ")
end

-- Draw hints as key caps from column `x` of row `y`, no further than
-- column `last`.
local function drawHints(c, y, x, parts, last)
  for i, h in ipairs(parts) do
    if i > 1 then x = x + 2 end
    if x > last then return end
    if h[1] ~= "" then x = c:text(y, x, " " .. h[1] .. " ", "key") end
    x = c:text(y, x, cut(h[2], last - x + 1), "muted")
  end
end

-- The fields that are not empty, joined with " · ".
local function joined(...)
  local out = {}
  for i = 1, select("#", ...) do
    local f = select(i, ...)
    if f and f ~= "" then out[#out + 1] = f end
  end
  return table.concat(out, " · ")
end

local function plural(n, one, many)
  return n == 1 and one or many
end

-- ---- the list's data ----------------------------------------------------

local function setNotice(text)
  st.notice = text
  st.notice_until = now() + notice_ms
end

local function noticeShown()
  if st.notice and now() < st.notice_until then return st.notice end
  return nil
end

local function sessionById(id)
  for _, s in ipairs(st.sessions) do
    if s.id == id then return s end
  end
  return nil
end

local pos_hint = 1

local function position()
  local r = st.rows[pos_hint]
  if r and r.key == st.selected then return pos_hint end
  for i, row in ipairs(st.rows) do
    if row.key == st.selected then
      pos_hint = i
      return i
    end
  end
  return nil
end

local function current()
  local at = position()
  return at and st.rows[at] or nil
end

local function currentSession()
  local r = current()
  return r and r.s or nil
end

local function syncLastDetached(last_detached)
  if type(last_detached) ~= "table" or #last_detached == 0 then return end
  local mru, seen = {}, {}
  for _, raw in ipairs(last_detached) do
    local key
    if type(raw) == "string" and raw:sub(1, 6) == "group:" then
      key = "g:" .. raw:sub(7)
    else
      key = tonumber(raw)
    end
    if key and not seen[key] then
      seen[key] = true
      mru[#mru + 1] = key
    end
  end
  for _, old in ipairs(st.mru) do
    if not seen[old] then
      seen[old] = true
      mru[#mru + 1] = old
    end
  end
  st.mru = mru
end

-- Rebuild the rows, most urgent first. The selection stays on its row;
-- when that row is gone, on the one that took its place `pos`; the first
-- time, on the most urgent running session.
local function applyFilter(pos)
  -- Native: a long list costs a callback little.
  local rows, sum = launcher.pick(st.sessions, st.only and {} or st.groups, st.filter, st.only)
  -- The viewer keeps the order the person saw, so its neighbours stay put
  -- while urgency changes; rows that are new go last.
  if st.mode == "view" and #st.rows > 0 then
    local was, at = {}, {}
    for i, r in ipairs(st.rows) do was[r.key] = i end
    for i, r in ipairs(rows) do at[r.key] = i end
    table.sort(rows, function(a, b)
      local wa, wb = was[a.key] or math.huge, was[b.key] or math.huge
      if wa ~= wb then return wa < wb end
      return at[a.key] < at[b.key]
    end)
  end
  st.rows = rows
  st.base = sum
  st.running, st.need, st.failed = sum.running, sum.need, sum.failed
  -- The viewer shows sessions only: from a group's row it goes to the
  -- nearest session above, else back to the list.
  local function viewSession()
    local at = position()
    if st.mode ~= "view" or not at or rows[at].s then return end
    for i = at, 1, -1 do
      if rows[i].s then
        st.selected = rows[i].key
        return
      end
    end
    st.mode = "list"
  end
  if st.only then return end
  if st.selected ~= nil and position() then return viewSession() end
  if #rows == 0 then
    if st.mode == "view" then st.mode = "list" end
    return
  end
  if st.selected ~= nil and pos then
    st.selected = rows[math.min(pos, #rows)].key
    return viewSession()
  end
  for _, r in ipairs(rows) do
    if r.s and r.s.state == "running" and not r.s.self then
      st.selected = r.key
      return
    end
  end
  st.selected = rows[1].key
end

local relayout -- below

local refreshing, again = nil, false

-- Read the sessions and groups again, and show them. A read that never
-- finished, as one the time budget stopped, gives way after a while.
local function refresh()
  if refreshing and now() - refreshing < 30000 then
    again = true
    return
  end
  refreshing = now()
  repeat
    again = false
    local list, last_detached = launcher.sessions()
    if list then
      -- The viewer of `attach -r` shows its session from now.
      if not st.loaded then st.view_since = now() end
      st.loaded = true
      if st.disconnected then
        st.disconnected = false
        st.notice_until = 0
      end
      syncLastDetached(last_detached)
      local groups = st.only and {} or launcher.groups() or st.groups
      local pos = position()
      st.sessions = list
      st.groups = groups
      applyFilter(pos)
    else
      st.disconnected = true
      setNotice("lost contact with the daemon; retrying")
    end
  until not again
  refreshing = nil
  relayout()
end

-- ---- layout --------------------------------------------------------------

local function window()
  return launcher.window()
end

local function tooSmall()
  local cols, rows = window()
  return cols < min_cols or rows < min_rows
end

local function hasPreview()
  local cols, rows = window()
  return st.preview_on and rows >= 14 and cols >= 40
end

local function listHeight()
  local _, rows = window()
  if not hasPreview() then return math.max(rows - 3, 0) end
  return math.min(math.max(#st.rows, 1), math.max(3, (rows - 4) // 3))
end

-- The session a row shows: a group's most urgent member, the newest
-- among equals.
local function shownSession(r)
  if not r then return nil end
  if r.s then return r.s end
  local best
  for _, m in ipairs(r.g.sessions) do
    local s = sessionById(m.id)
    if s and (not best or s.rank < best.rank or (s.rank == best.rank and s.id > best.id)) then best = s end
  end
  return best
end

local preview_timer, preview_for

-- Show the selected session where the mode wants it: a preview below the
-- list once the cursor rested, or the viewer's whole window.
local function syncPlace()
  local want
  local s
  if not tooSmall() then
    if st.mode == "view" then
      s = currentSession()
      if s and not s.self then
        local _, rows = window()
        want = {id = s.id, watch = "view", row = 1, rows = rows}
      end
    elseif hasPreview() then
      s = shownSession(current())
      if s and not s.self then
        local _, rows = window()
        local top = 3 + listHeight() + 1
        want = {id = s.id, watch = "preview", row = top, rows = rows - top}
      end
    end
  end
  local have = st.preview
  if have and want and have.id == want.id and have.watch == want.watch and have.row == want.row and have.rows == want.rows then return end
  if have and (not want or have.id ~= want.id) then wisp.unplace(have.id) end
  st.preview = nil
  if not want then
    if preview_timer then preview_timer() end
    preview_timer = nil
    return
  end
  -- A session taller than its place shows its last rows: the bottom is
  -- where a shell's prompt or a program's input usually is.
  local function place()
    local last = "last:" .. math.min(want.rows, 1000)
    wisp.place(want.id, {col = 1, row = want.row, cols = "100%", rows = want.rows}, {resize = "keep", rows = last})
    st.preview = want
  end
  -- The list waits for the cursor to rest, so scrolling opens no streams.
  if want.watch == "preview" and not (have and have.id == want.id) then
    if preview_timer and preview_for == want.id then return end
    if preview_timer then preview_timer() end
    preview_for = want.id
    preview_timer = wisp.after(preview_ms, function()
      preview_timer = nil
      place()
    end)
    return
  end
  if preview_timer then preview_timer() end
  preview_timer = nil
  place()
end

local drawList, drawFooter, drawBadge, drawHelp, drawInspect

local function closeLayer(name)
  if layers[name] then layers[name]:close() end
  layers[name] = nil
end

local function badgeLines()
  local s = currentSession()
  if not s then return nil end
  local cols, rows = window()
  local name = s.name and (" " .. s.name) or ""
  local ro = s.read_only and " [RO]" or ""
  local crop = ""
  if s.cols > cols or s.rows > rows then crop = string.format(" · %dx%d of %dx%d", cols, rows, s.cols, s.rows) end
  local line1
  if st.only then
    line1 = " " .. joined(string.format("#%d%s%s", s.id, name, ro), s.command, s.word .. crop) .. " "
  else
    line1 = " ◂ " .. joined(string.format("#%d%s%s", s.id, name, ro), s.command, s.word .. crop) ..
      string.format("  %d/%d ▸ ", position() or 1, #st.rows)
  end
  local back = st.only and "quit" or "back"
  local room = cols - 2
  local line2
  local ended = s.ended or "ended"
  if st.prompt then
    line2 = st.prompt_text()
  elseif noticeShown() then
    line2 = noticeShown()
  elseif st.ended_view == s.id then
    line2 = info.no_keys and ended or (ended .. " · Esc " .. back)
  elseif info.no_keys then
    line2 = ""
  elseif st.offer_force == s.id or s.writer then
    line2 = hintText(fitHints({{"Enter/A", "take over", 0}, {"←/→", "switch", 1}, {"Esc", back, 0}}, room))
  elseif st.only then
    line2 = hintText(fitHints({{"Enter/a", "attach", 1}, {"i", "pin", 2}, {"Esc", "quit", 0}}, room))
  else
    line2 = hintText(fitHints({{"←/→", "switch", 1}, {"Enter/a", "attach", 1}, {"i", "pin", 2}, {"Esc", "back", 0}}, room))
  end
  return line1, line2
end

local function badgeShown()
  local s = currentSession()
  if not s then return st.only ~= nil end
  return st.overlay_pinned or now() < st.overlay_until or noticeShown() ~= nil or st.prompt ~= nil or st.ended_view == s.id
end

-- Bring the layers and the place up to date with the mode, the window,
-- and the rows.
function relayout()
  local cols, rows = window()
  if st.mode == "list" or tooSmall() then
    closeLayer("badge")
    local h = rows
    if not tooSmall() then
      local s = shownSession(current())
      local previewed = hasPreview() and s and not s.self and not launcher.refusal(s.id)
      h = previewed and (3 + listHeight()) or (rows - 1)
    end
    local rect = {col = 1, row = 1, cols = "100%", rows = math.max(h, 0)}
    if layers.list then
      layers.list:move(rect)
    else
      rect.modal = true
      layers.list = wisp.layer(rect)
      layers.list:bind("*", "key")
      layers.list:draw(function(c) drawList(c) end)
    end
    if not tooSmall() and not layers.foot then
      layers.foot = wisp.layer{anchor = "bottom", cols = "100%", rows = 1}
      layers.foot:draw(function(c) drawFooter(c) end)
    elseif tooSmall() then
      closeLayer("foot")
    end
  else
    closeLayer("list")
    closeLayer("foot")
    local rect
    if not currentSession() and st.loaded then
      rect = {col = 1, row = 1, cols = "100%", rows = "100%"}
    elseif not currentSession() then
      rect = {anchor = "top-right", cols = 0, rows = 0}
    elseif launcher.refusal(currentSession().id) then
      rect = {col = 1, row = 1, cols = "100%", rows = "100%"}
    elseif badgeShown() then
      local line1, line2 = badgeLines()
      local w = math.min(cols, math.max(width(line1), width(line2) + 2))
      rect = {anchor = "top-right", cols = w, rows = line2 ~= "" and 2 or 1}
    else
      -- Persistent compact read-only corner pill while watching a session.
      rect = {anchor = "top-right", cols = 4, rows = 1}
    end
    if layers.badge then
      layers.badge:move(rect)
    else
      rect.z = 1
      layers.badge = wisp.layer(rect)
      layers.badge:draw(function(c) drawBadge(c) end)
    end
  end
  if st.help and not layers.help then
    local lines = drawHelp(nil)
    layers.help = wisp.layer{anchor = "center", cols = math.min(cols, 62), rows = math.min(rows, #lines + 2), modal = true, z = 10}
    layers.help:bind("*", "key")
    layers.help:draw(function(c) drawHelp(c) end)
  elseif not st.help then
    closeLayer("help")
  end
  if st.inspect and not layers.inspect then
    local lines = drawInspect(nil)
    if #lines > 0 then
      layers.inspect = wisp.layer{anchor = "center", cols = math.min(cols, 66), rows = math.min(rows, #lines + 2), modal = true, z = 8}
      layers.inspect:bind("*", "key")
      layers.inspect:draw(function(c) drawInspect(c) end)
    else
      st.inspect = nil
    end
  elseif not st.inspect then
    closeLayer("inspect")
  end
  syncPlace()
end

-- ---- drawing -------------------------------------------------------------

-- Where the list's columns go: a width of 0 leaves one out. COMMAND goes
-- first when the terminal is narrow, then AGE, then names are cut, and
-- the writer goes last.
local function columns(cols)
  local b = st.base
  local l = {id = b.id, name = b.name, state = b.state, age = 4, writer = b.writer, command = true}
  local function total()
    local w = 3 + l.id + 2 + l.state
    if l.name > 0 then w = w + l.name + 2 end
    if l.age > 0 then w = w + 2 + l.age end
    if l.writer > 0 then w = w + 2 + l.writer end
    if l.command then w = w + 2 + 10 end
    return w
  end
  if total() > cols then l.command = false end
  if total() > cols then l.age = 0 end
  if l.name > 4 and total() > cols then l.name = math.max(4, l.name - (total() - cols)) end
  if total() > cols then l.writer = 0 end
  return l
end

-- One column's cell, padded to `w`; numbers are right-aligned. Returns
-- the column after it and its gap.
local function column(c, y, x, w, text, tone, right)
  text = cut(text, w)
  local at = right and (x + w - width(text)) or x
  c:text(y, at, text, tone)
  return x + w + 2
end

-- The header: the counts that matter, exceptions on pills. When it is
-- narrow the name goes first, then the running count, the session count,
-- and the failures; who needs the person stays longest.
local function header(c, cols)
  local filter
  if st.filtering or st.filter ~= "" then
    local total = #st.sessions + (st.only and 0 or #st.groups)
    filter = cut(string.format(" /%s%s %d/%d ", st.filter, st.filtering and "▏" or "", #st.rows, total), cols)
  end
  local room = cols - 1 - (filter and width(filter) + 1 or 0)
  if st.disconnected then
    c:text(1, 2, cut("wisp · not connected: the list may be out of date", math.max(room, 0)), "attention")
  else
    local n, need, failed = #st.sessions, st.need, st.failed
    -- {parts, keep}: parts are {text, tone}; the lowest keep goes first.
    local segs = {{{{"wisp", "accent+bold"}}, 1}}
    segs[#segs + 1] = {{{n == 0 and "no sessions" or string.format("%d %s", n, plural(n, "session", "sessions")), "plain"}}, 3}
    if need > 0 then
      segs[#segs + 1] = {{{" " .. need .. " ", "pill_warn"}, {" " .. plural(need, "needs", "need") .. " you", "plain"}}, 5}
    end
    if failed > 0 then segs[#segs + 1] = {{{" " .. failed .. " ", "pill_err"}, {" failed", "plain"}}, 4} end
    if st.running > 0 then segs[#segs + 1] = {{{st.running .. " running", "muted"}}, 2} end
    local function total()
      local w = 0
      for i, seg in ipairs(segs) do
        if i > 1 then w = w + 3 end
        for _, p in ipairs(seg[1]) do w = w + width(p[1]) end
      end
      return w
    end
    while #segs > 1 and total() > room do
      local low = 1
      for i, seg in ipairs(segs) do
        if seg[2] < segs[low][2] then low = i end
      end
      table.remove(segs, low)
    end
    local x = 2
    for i, seg in ipairs(segs) do
      if i > 1 then x = c:text(1, x, " · ", "muted") end
      for _, p in ipairs(seg[1]) do
        local left = room - (x - 2)
        if left <= 0 then break end
        x = c:text(1, x, cut(p[1], left), p[2])
      end
    end
  end
  if filter then c:text(1, math.max(1, cols - width(filter) + 1), filter, "accent") end
end

-- The tones of a session's row and of its state word: only exceptions
-- are coloured, and what is quiet or ended recedes.
local function rowTones(s, sel)
  local tone = st.disconnected and "muted" or (s.tone or "")
  if sel then
    local base = "selection+bold"
    if tone ~= "" and tone ~= "muted" then return base, base .. "+" .. tone end
    return base, base
  end
  return tone == "muted" and "muted" or "plain", tone ~= "" and tone or "plain"
end

local function writerLabel(s)
  if s.self then return self_label end
  local base = s.writer and ("◆ " .. s.writer) or ""
  if s.viewers and s.viewers > 0 then
    local v = string.format("%dv", s.viewers)
    base = base ~= "" and (base .. " +" .. v) or v
  end
  if s.read_only then
    base = base ~= "" and (base .. " RO") or "RO"
  end
  return base
end

-- With no sessions at all: a small panel with the keys that start one,
-- or plain lines where it does not fit.
local function drawEmpty(c, cols)
  local title = "No sessions yet"
  local keys = {}
  if not info.no_keys then
    keys = {{"n", "new shell"}, {"s", "start from the start file"}, {"?", "all keys"}, {"q", "quit"}}
  end
  local tail = "or: wisp run -a <command>"
  local inner = math.max(width(title) + 2, width(tail))
  for _, k in ipairs(keys) do inner = math.max(inner, width(k[1]) + 3 + width(k[2])) end
  local w, h = inner + 4, #keys + (#keys > 0 and 4 or 3)
  local avail = c.rows - 2
  if w > cols - 2 or h > avail then
    c:text(3, 3, cut("No sessions yet. Press n for a new shell, or: wisp run -a <command>", cols - 4), "muted")
    c:text(4, 3, cut("or in the background: wisp run -n NAME <command>", cols - 4), "muted")
    c:text(5, 3, cut("'wisp help' lists every command.", cols - 4), "muted")
    return
  end
  local top = 3 + math.max(0, (avail - h) // 2)
  local left = (cols - w) // 2 + 1
  c:fill(top, left, h, w, "panel")
  c:box(top, left, h, w, "panel_edge")
  c:text(top, left + 2, " " .. title .. " ", "panel+bold")
  local y = top + 1
  for _, k in ipairs(keys) do
    local x = c:text(y, left + 2, " " .. k[1] .. " ", "key")
    c:text(y, x + 1, k[2], "panel")
    y = y + 1
  end
  if #keys > 0 then y = y + 1 end
  c:text(y, left + 2, tail, "panel+muted")
end

function drawList(c)
  local cols = c.cols
  local _, wrows = window()
  if tooSmall() then
    local msg = cols >= 18 and "terminal too small" or "too small"
    c:text(wrows // 2 + 1, math.max((cols - #msg) // 2, 0) + 1, msg, "bold")
    return
  end
  header(c, cols)
  if #st.rows == 0 and #st.sessions == 0 then
    if st.loaded then drawEmpty(c, cols) end
    return
  end
  local l = columns(cols)
  local head = "muted"
  c:text(2, 2, "!", head)
  local x = column(c, 2, 4, l.id, "ID", head, true)
  if l.name > 0 then x = column(c, 2, x, l.name, "NAME", head) end
  x = column(c, 2, x, l.state, "STATE", head)
  if l.age > 0 then x = column(c, 2, x, l.age, "AGE", head, true) end
  if l.writer > 0 then x = column(c, 2, x, l.writer, "WRITER", head) end
  if l.command then c:text(2, x, "COMMAND", head) end

  local height = listHeight()
  local pos = position() or 1
  if pos - 1 < st.scroll then st.scroll = pos - 1 end
  if pos > st.scroll + height then st.scroll = pos - height end
  st.scroll = math.max(math.min(st.scroll, #st.rows - height), 0)
  if #st.rows == 0 then c:text(3, 5, "No session matches the filter.", "muted") end
  local edge = icon("edge", "▌")
  for r = 1, height do
    local row = st.rows[st.scroll + r]
    if not row then break end
    local y = 2 + r
    local sel = st.selected == row.key
    local s = row.s
    c:text(y, 1, string.rep(" ", cols), sel and "selection" or "plain", "key")
    -- The left edge marks the selected row, and production sessions in
    -- the error tone.
    local edge_tone = (s and s.prod and not st.disconnected) and "error" or (sel and "accent" or nil)
    if edge_tone then c:text(y, 1, edge, edge_tone) end
    if s then
      local base, state_tone = rowTones(s, sel)
      if s.needs then
        c:text(y, 2, "!", st.disconnected and "muted" or (sel and "selection+attention+bold" or "attention+bold"))
      end
      x = column(c, y, 4, l.id, tostring(s.id), base, true)
      if l.name > 0 then
        local name = s.label or ""
        if row.member then name = "  " .. (s.name or s.member or s.label or "") end
        local tone = base
        if s.label_auto and not s.name and not (row.member and s.member) then
          tone = sel and base or "muted"
        end
        x = column(c, y, x, l.name, name, tone)
      end
      local state_word = s.read_only and (s.word .. " RO") or s.word
      x = column(c, y, x, l.state, state_word, state_tone)
      if l.age > 0 then x = column(c, y, x, l.age, s.age, base, true) end
      if l.writer > 0 then
        x = column(c, y, x, l.writer, writerLabel(s), base)
      end
      if l.command then
        if s.prod and s.env then x = c:text(y, x, " " .. cut(s.env:upper(), 8) .. " ", "pill_err") + 1 end
        c:text(y, x, s.command, base)
      end
    else
      local g = row.g
      local base = sel and "selection+bold" or (st.disconnected and "muted" or "plain")
      x = 4 + l.id + 2
      if l.name > 0 then x = column(c, y, x, l.name, icon("group", "▸") .. " " .. g.name, base) end
      x = column(c, y, x, l.state, "group", sel and base or (st.disconnected and "muted" or "accent"))
      if l.age > 0 then x = x + l.age + 2 end
      if l.writer > 0 then
        x = column(c, y, x, l.writer, g.attaches > 0 and "◆ attached" or "", base)
      end
      if l.command then
        c:text(y, x, string.format("%d %s, %d running", #g.sessions, plural(#g.sessions, "session", "sessions"), g.running), base)
      end
    end
  end
  if #st.rows > height then
    local at = string.format(" %d/%d", pos, #st.rows)
    c:text(2, math.max(1, cols - #at + 1), at, head)
  end
  if hasPreview() and c.rows > 2 + height then
    local y = 3 + height
    c:text(y, 1, string.rep("─", cols), "border")
    local r = current()
    local s = shownSession(r)
    if r and r.g then
      c:text(y, 3, cut(string.format(" group %s · %d %s, %d running ", r.g.name, #r.g.sessions, plural(#r.g.sessions, "session", "sessions"), r.g.running), cols - 4), "bold")
    elseif s then
      local extra = ""
      if s.env or s.host then extra = extra .. " · " .. (s.env or "") .. (s.host and ("@" .. s.host) or "") end
      if s.read_only then extra = extra .. " · RO" end
      if s.viewers and s.viewers > 0 then extra = extra .. string.format(" · %dv", s.viewers) end
      if s.unseen_notify and s.notification then
        local nt = s.notification.title or s.notification.text or ""
        if nt ~= "" then extra = extra .. " · " .. nt end
      end
      local title = " " .. joined(string.format("#%d%s", s.id, s.name and (" " .. s.name) or ""), s.command, s.word,
        string.format("%dx%d", s.cols, s.rows)) .. extra .. " "
      c:text(y, 3, cut(title, cols - 4), "bold")
    end
    if s and s.self then
      c:text(y + 2, 3, "This is the terminal the launcher runs in.", "muted")
    elseif s and launcher.refusal(s.id) then
      c:text(y + 2, 3, cut(launcher.refusal(s.id), cols - 4), "error")
    end
  end
end

function st.prompt_text()
  local p = st.prompt
  if not p then return "" end
  if p.kind == "rename" then
    return string.format("rename #%d: %s▏  Enter save  Esc cancel  (empty: no name)", p.id, st.entry)
  elseif p.kind == "stop_restart" then
    local s = sessionById(p.id)
    local name = s and s.name and (" " .. s.name) or ""
    return string.format("stop and restart #%d%s? y/N", p.id, name)
  end
  local s = sessionById(p.id)
  local name = s and s.name and (" " .. s.name) or ""
  return string.format("%s #%d%s? y/N", p.kind, p.id, name)
end

function drawFooter(c)
  local room = c.cols - 2
  if st.prompt then return c:text(1, 2, cut(st.prompt_text(), room), "attention") end
  local n = noticeShown()
  if n then return c:text(1, 2, cut(n, room), "attention") end
  local hints
  if st.filtering then
    hints = {{"", "type to filter (* and ? are patterns)", 2}, {"Enter", "done", 0}, {"Esc", "clear", 1}}
  elseif st.offer_force then
    hints = {{"A", "take over", 0}, {"Enter", "view", 1}, {"q", "quit", 0}}
  elseif #st.sessions > st.running then
    hints = {{"Enter", "view", 1}, {"a", "attach", 1}, {"D", "clear ended", 2}, {"n", "new", 2}, {"/", "filter", 2}, {"s", "start", 3}, {"?", "keys", 0}, {"q", "quit", 0}, {"", "·  wisp help: commands", 4}}
  else
    hints = {{"Enter", "view", 1}, {"a", "attach", 1}, {"n", "new", 2}, {"/", "filter", 2}, {"s", "start", 3}, {"?", "keys", 0}, {"q", "quit", 0}, {"", "·  wisp help: commands", 4}}
  end
  drawHints(c, 1, 2, fitHints(hints, room, true), c.cols - 1)
end

function drawBadge(c)
  local s = currentSession()
  if not s then
    if st.only then c:text(c.rows // 2 + 1, 3, "the session is gone", "error") end
    return
  end
  local why = launcher.refusal(s.id)
  if not why and not badgeShown() then
    -- Persistent compact read-only corner pill.
    c:text(1, 1, " RO ", "inverse+dim")
    return
  end
  local line1, line2 = badgeLines()
  local w, x = c.cols, 1
  -- Over a session that cannot be shown, the badge sits in the top right
  -- of a window that says why.
  if why then
    w = math.min(c.cols, math.max(width(line1), width(line2) + 2))
    x = c.cols - w + 1
    c:text(c.rows // 2 + 1, 3, cut(why, c.cols - 4), "error")
  end
  c:text(1, x, string.rep(" ", w), "inverse")
  c:text(1, x, line1, "inverse+bold")
  if c.rows > 1 and line2 ~= "" then
    c:text(2, x, string.rep(" ", w), "inverse")
    c:text(2, x + 1, line2, "inverse")
  end
end

-- Inspect modal for the selected session (`I`).
function drawInspect(c)
  local s = st.inspect and sessionById(st.inspect) or nil
  if not s then return {} end
  local lines = {
    string.format("Session #%d%s  (any key closes)", s.id, s.name and (" · " .. s.name) or ""),
    string.format("  state:     %s (%s)%s", s.state, s.word, s.read_only and " [read-only]" or ""),
    string.format("  transport: %s%s", s.transport or "pty", s.pid and (" · pid " .. tostring(s.pid)) or ""),
    string.format("  size:      %dx%d · history %d rows · viewers %d", s.cols, s.rows, s.history_rows or 0, s.viewers or 0),
    string.format("  command:   %s", s.command or ""),
  }
  if s.cwd and s.cwd ~= "" then lines[#lines + 1] = "  cwd:       " .. s.cwd end
  if s.title and s.title ~= "" then lines[#lines + 1] = "  title:     " .. s.title end
  if s.writer then lines[#lines + 1] = "  writer:    " .. s.writer end
  if s.group then lines[#lines + 1] = "  group:     " .. s.group .. (s.member and ("/" .. s.member) or "") end
  if s.recording or (s.recording_segments and s.recording_segments > 0) then
    lines[#lines + 1] = string.format("  recording: %s (%d %s)", s.recording and "active" or "stopped", s.recording_segments or 0, plural(s.recording_segments or 0, "segment", "segments"))
  end
  if s.notification then
    local parts = {}
    if s.notification.title and s.notification.title ~= "" then parts[#parts + 1] = s.notification.title end
    if s.notification.text and s.notification.text ~= "" then parts[#parts + 1] = s.notification.text end
    if #parts > 0 then lines[#lines + 1] = "  notify:    " .. table.concat(parts, ": ") end
  end
  if s.ended then
    lines[#lines + 1] = "  ended:     " .. s.ended .. (s.ended_by and (" (by " .. s.ended_by .. ")") or "")
  end
  if s.meta then
    local keys = {}
    for k in pairs(s.meta) do keys[#keys + 1] = k end
    table.sort(keys)
    for _, k in ipairs(keys) do
      lines[#lines + 1] = string.format("  meta.%s: %s", k, tostring(s.meta[k]))
    end
  end
  if c then
    for y = 1, c.rows do c:text(y, 1, string.rep(" ", c.cols), "inverse") end
    for i, l in ipairs(lines) do
      if i + 1 > c.rows then break end
      c:text(i + 1, 3, cut(l, c.cols - 4), i == 1 and "inverse+bold" or "inverse")
    end
  end
  return lines
end

-- The help's lines, those that fit; drawn on `c` when given.
function drawHelp(c)
  local all = {
    {"wisp: sessions (any key closes this)", 0},
    {"In the list", 0},
    {"  ↑/↓ k/j      move (PgUp/PgDn, Home/End g/G)", 0},
    {"  Enter v      view the session, read-only", 0},
    {"  n            start a new shell and attach to it", 1},
    {"  i            preview on or off", 2},
    {"  /            filter: name, command, directory, title", 1},
    {"  s            start an id or group of the start file, attached", 1},
    {"  q            quit (Esc clears the filter)", 0},
    {"In the list and the viewer", 0},
    {"  a / A        attach / take over from its writer", 0},
    {"               (on a group: attach to the group)", 2},
    {"  -            the session attached before", 2},
    {"  Tab S-Tab    next / previous session that needs you", 1},
    {"  Space        mark the session seen", 1},
    {"  I / y        inspect metadata / copy screen (OSC 52)", 1},
    {"  P / o        replay recording / history in $PAGER", 1},
    {"  d / D        remove ended session / all ended sessions", 1},
    {"  x / r        stop / restart (asks first)", 1},
    {"  R            rename (Ctrl-U clears the name)", 2},
    {"In the viewer", 1},
    {"  ←/→ h/l      previous / next session", 1},
    {"  Enter        attach (or take over if displaced)", 1},
    {"  i            pin the overlay;  Esc q  back", 1},
    {"While attached", 0},
    {string.format("  %-13sopen command strip / back to list", info.detach_key), 0},
    {"Commands for scripts: wisp help", 2},
  }
  local _, rows = window()
  local room = rows - 2
  local level = 2
  while level > 0 do
    local n = 0
    for _, l in ipairs(all) do
      if l[2] <= level then n = n + 1 end
    end
    if n <= room then break end
    level = level - 1
  end
  local lines = {}
  for _, l in ipairs(all) do
    if l[2] <= level then lines[#lines + 1] = l[1] end
  end
  if c then
    for y = 1, c.rows do c:text(y, 1, string.rep(" ", c.cols), "inverse") end
    for i, l in ipairs(lines) do
      if i + 1 > c.rows then break end
      c:text(i + 1, 3, cut(l, c.cols - 4), "inverse")
    end
  end
  return lines
end

-- ---- moving ----------------------------------------------------------------

local function select(key)
  if st.selected == key then return end
  st.selected = key
  st.offer_force = nil
  st.ended_view = nil
  if st.mode == "view" then
    st.overlay_until = now() + overlay_ms
    st.view_since = now()
  end
end

local function move(delta)
  if #st.rows == 0 then return end
  local pos = position() or 1
  local at = math.max(1, math.min(pos + delta, #st.rows))
  -- The viewer shows sessions only.
  if st.mode == "view" then
    while st.rows[at] and not st.rows[at].s do at = at + (delta < 0 and -1 or 1) end
    if not st.rows[at] then return end
  end
  select(st.rows[at].key)
end

local function nextMarked(backwards)
  local n = #st.rows
  if n == 0 then return end
  local start = position() or 1
  for step = 1, n do
    local at = backwards and ((start - 1 - step) % n) + 1 or ((start - 1 + step) % n) + 1
    local s = st.rows[at].s
    if s and s.needs and not s.self then return select(s.id) end
  end
  setNotice("no session needs you")
end

local function remember(id)
  for i, m in ipairs(st.mru) do
    if m == id then
      table.remove(st.mru, i)
      break
    end
  end
  table.insert(st.mru, 1, id)
end

local function lastAttached()
  for _, id in ipairs(st.mru) do
    if id ~= st.selected then
      for _, r in ipairs(st.rows) do
        if r.key == id then return select(id) end
      end
    end
  end
  setNotice("no other session was attached from here")
end

local function changedMode()
  st.guard_until = now() + guard_ms
end

local function selfNotice(id)
  setNotice(string.format("#%d is this terminal; it cannot be viewed or attached from here", id))
end

local function groupNotice(g)
  setNotice(string.format("%s is a group; a attaches to it", g.name))
end

local function view()
  local r = current()
  if not r then return end
  if r.g then return groupNotice(r.g) end
  if r.s.self then return selfNotice(r.s.id) end
  st.mode = "view"
  changedMode()
  st.view_since = now()
  st.overlay_until = now() + overlay_ms
end

local function back()
  if st.only then return launcher.quit(0) end
  st.mode = "list"
  st.ended_view = nil
  changedMode()
end

-- ---- acting ----------------------------------------------------------------

local function ackSelected()
  local s = currentSession()
  if not s then return end
  local ok, _, err = launcher.ack(s)
  if ok then setNotice(string.format("#%d marked seen", s.id)) else setNotice(string.format("cannot mark #%d seen: %s", s.id, err)) end
  refresh()
end

-- The viewer acks a session it has shown for a second, with what the
-- list said of it, and again when that shows something new.
local function ackViewed()
  if st.mode ~= "view" or st.help or st.inspect or tooSmall() then return end
  local s = currentSession()
  if not s or s.self or launcher.refusal(s.id) or now() - st.view_since < view_ack_ms then return end
  local last = st.acked
  if last and last.id == s.id and (not s.needs or (last.seq == s.seq and last.bell_count == s.bell_count and
      last.notification_count == s.notification_count and last.hit_seq == s.hit_seq and last.state == s.state)) then
    return
  end
  st.acked = {id = s.id, seq = s.seq, bell_count = s.bell_count, notification_count = s.notification_count, hit_seq = s.hit_seq, state = s.state}
  if not launcher.ack(s) then st.acked = nil end
end

local function stopSession(id)
  setNotice(string.format("stopping #%d…", id))
  relayout()
  local ok, _, err = launcher.stop(id)
  setNotice(ok and string.format("stopped #%d", id) or string.format("cannot stop #%d: %s", id, err))
  refresh()
end

local function removeSession(id)
  local ok, _, err = launcher.remove(id)
  setNotice(ok and string.format("removed #%d", id) or string.format("cannot remove #%d: %s", id, err))
  refresh()
end

local function pruneSessions(ids)
  setNotice(string.format("removing %d ended %s…", #ids, plural(#ids, "session", "sessions")))
  relayout()
  local count, _, err = launcher.remove_many(ids)
  if count then
    setNotice(string.format("removed %d ended %s", count, plural(count, "session", "sessions")))
  else
    setNotice(string.format("cannot remove ended sessions: %s", err or "error"))
  end
  refresh()
end

local function restartSession(id)
  setNotice(string.format("restarting #%d…", id))
  relayout()
  local new, _, err = launcher.restart(id)
  if not new then
    setNotice(string.format("cannot restart #%d: %s", id, err))
  else
    setNotice(string.format("restarted #%d as #%d", id, new))
    st.selected = new
    st.view_since = now()
    if st.only then st.only = new end
  end
  refresh()
end

local function stopAndRestartSession(id)
  setNotice(string.format("stopping #%d before restart…", id))
  relayout()
  local ok, _, err = launcher.stop(id)
  if not ok then
    setNotice(string.format("cannot stop #%d: %s", id, err))
    return refresh()
  end
  return restartSession(id)
end

local attachStarted -- below

local function newShell()
  setNotice("starting new shell…")
  relayout()
  local new_id, _, err = launcher.new_shell()
  if not new_id then
    setNotice(string.format("cannot start shell: %s", err or "error"))
    return refresh()
  end
  st.selected = new_id
  setNotice(string.format("started shell #%d", new_id))
  refresh()
  return attachStarted(new_id)
end

local function copySelected()
  local s = currentSession()
  if not s then
    local r = current()
    if r and r.g then groupNotice(r.g) end
    return
  end
  if s.self then return selfNotice(s.id) end
  local ok, _, err = launcher.copy(s.id)
  if ok then
    setNotice(string.format("copied #%d screen to clipboard", s.id))
  else
    setNotice(string.format("cannot copy #%d: %s", s.id, err or "error"))
  end
end

local function replaySelected()
  local s = currentSession()
  if not s then
    local r = current()
    if r and r.g then groupNotice(r.g) end
    return
  end
  if not s.recording and (not s.recording_segments or s.recording_segments == 0) then
    return setNotice(string.format("#%d has no recording", s.id))
  end
  local path, _, err = launcher.record_path(s.id)
  if not path or path == "" then
    return setNotice(string.format("cannot replay #%d: %s", s.id, err or "no recording file"))
  end
  local code = launcher.play(path)
  st.guard_until = now() + guard_ms
  st.settle_until = now() + guard_ms
  if code and code ~= 0 then setNotice(string.format("replay exited %d", code)) end
  refresh()
end

local function renameSession(id, name)
  local ok, code, err = launcher.rename(id, name)
  if ok then
    setNotice(name == "" and string.format("#%d has no name now", id) or string.format("#%d is named %s now", id, name))
  elseif code == "bad_name" then
    setNotice(string.format("cannot name #%d '%s': %s", id, name, err))
  else
    setNotice(string.format("cannot rename #%d: %s", id, err))
  end
  refresh()
end

local function openHistory()
  local s = currentSession()
  if not s then
    local r = current()
    if r and r.g then groupNotice(r.g) end
    return
  end
  if s.self then return selfNotice(s.id) end
  local ok, _, err = launcher.history(s.id)
  if not ok then setNotice(err) end
  st.guard_until = now() + guard_ms
end

-- Hand the terminal to the selected session until it is detached or
-- ends, then come back: to the same mode after a detach, with the
-- cursor on the session; to the list after an exit, with the session
-- shown as ended (the viewer of `attach -r` shows its final screen); to
-- the viewer after a takeover; or jump straight to another session on
-- switch_session.
local function attachSelected(force)
  while true do
    local switched = false
    local r = current()
    if not r then return end
    if r.g then
      local name = r.g.name
      st.notice_until = 0
      local outcome = launcher.attach(name, {group = true, force = force})
      st.guard_until = now() + guard_ms
      if outcome and outcome.kind ~= "refused" then st.settle_until = now() + guard_ms end
      if not outcome then
        setNotice(string.format("cannot attach to group %s", name))
      elseif outcome.kind == "detached" then
        setNotice(string.format("detached from group %s", name))
      elseif outcome.kind == "switch_session" then
        refresh()
        local target = outcome.text or ""
        if target ~= "" then
          local next_key = target:sub(1, 6) == "group:" and ("g:" .. target:sub(7)) or tonumber(target)
          if next_key then
            select(next_key)
            force = false
            switched = true
          end
        end
        if not switched then
          st.mode = "list"
          return
        end
      elseif outcome.text ~= "" then
        setNotice(outcome.text)
      end
      if not switched then return refresh() end
    else
      local s = r.s
      if s.self then return selfNotice(s.id) end
      if s.state ~= "running" then return setNotice(string.format("#%d has ended; there is nothing to control", s.id)) end
      st.notice_until = 0
      remember(s.id)
      local outcome, _, err = launcher.attach(s.id, {force = force})
      st.guard_until = now() + guard_ms
      -- A refused attach never had the terminal: nothing was typed for the
      -- session.
      if outcome and outcome.kind ~= "refused" then st.settle_until = now() + guard_ms end
      st.selected = s.id
      if not outcome then
        setNotice(string.format("cannot attach to #%d: %s", s.id, err))
        return refresh()
      end
      local kind = outcome.kind
      refresh()
      if kind == "detached" then
        setNotice(string.format("detached from #%d", s.id))
      elseif kind == "switch_session" then
        local target = outcome.text or ""
        if target ~= "" then
          local next_key = target:sub(1, 6) == "group:" and ("g:" .. target:sub(7)) or tonumber(target)
          if next_key then
            select(next_key)
            force = false
            switched = true
          end
        end
        if not switched then st.mode = "list" end
      elseif kind == "exited" then
        if st.only then
          st.mode = "view"
          st.ended_view = s.id
          st.view_since = now()
        else
          -- Back to the list, where the session shows as ended and its
          -- preview keeps the final screen.
          st.mode = "list"
          local text = string.gsub(outcome.text or "", "^wisp: ", "")
          if text ~= "" then setNotice(text) end
        end
      elseif kind == "taken" then
        local now_s = sessionById(s.id)
        st.mode = "view"
        st.view_since = now()
        st.overlay_until = now() + overlay_ms
        setNotice("taken over by " .. (now_s and now_s.writer or "another client"))
      elseif kind == "refused" and launcher.filter("writer", outcome.text) then
        st.offer_force = s.id
        setNotice(string.format("another client controls #%d; press A to take over", s.id))
      else
        setNotice(outcome.text)
      end
      if not switched then return end
    end
  end
end

-- Attach to what n or s just started, as attaching from the list would,
-- clearing a filter that hides it.
attachStarted = function(key)
  select(key)
  if not position() and st.filter ~= "" then
    st.filter = ""
    applyFilter()
  end
  if position() then return attachSelected(false) end
end

local function openMenu()
  local entries, err = launcher.entries()
  if not entries then return setNotice(err) end
  if #entries == 0 then return setNotice("the start file has nothing to start; 'wisp start --record <id>' writes a first block") end
  -- The view's palette lists them; the choice comes back as the start_entry action.
  local items = {}
  st.start_entries = {}
  for _, e in ipairs(entries) do
    local id = (e.group and "g:" or "s:") .. e.id
    st.start_entries[id] = e
    items[#items + 1] = {id = id, label = e.group and ("group " .. e.id) or e.id}
  end
  local ok, perr = launcher.choose{title = "start", items = items, action = "start_entry"}
  if not ok then setNotice(perr or "cannot show the start menu") end
end

local function startEntry(e)
  relayout()
  local before = 0
  for _, s in ipairs(st.sessions) do before = math.max(before, s.id) end
  local code = launcher.start(e.id)
  st.guard_until = now() + guard_ms
  st.settle_until = now() + guard_ms
  refresh()
  if code ~= 0 then return setNotice(string.format("wisp start %s failed (exit %d)", e.id, code)) end
  setNotice("started " .. e.id)
  -- Like `wisp start <id>`, attach to the session the block opened, or to
  -- the group.
  if e.group then return attachStarted("g:" .. e.id) end
  local named, newest
  for _, s in ipairs(st.sessions) do
    if s.name == e.id and s.state == "running" then named = s.id end
    if s.id > before and (not newest or s.id > newest) then newest = s.id end
  end
  if named then return attachStarted(named) end
  if newest then select(newest) end
end

-- ---- keys ------------------------------------------------------------------

local function isChar(key)
  return key ~= nil and utf8.len(key) == 1
end

local settle_chars = {}
for i = 1, #"jkhlnpgG-q?" do settle_chars[("jkhlnpgG-q?"):sub(i, i)] = true end

-- Keys that only move around, look, or leave: what works right after an
-- attach ended.
local function isSettle(key)
  if key == nil then return false end
  if key ~= "Ctrl-C" and key == info.detach_key then return true end
  local moves = {Up = 1, Down = 1, Left = 1, Right = 1, PgUp = 1, PgDn = 1, Home = 1, End = 1, Tab = 1, ["S-Tab"] = 1}
  if moves[key] then return true end
  -- In `attach -r`'s viewer Esc quits.
  if key == "Esc" then return st.only == nil end
  -- In the list n starts and attaches a shell, which a key meant for the
  -- program that just exited must not do.
  if key == "n" then return st.mode == "view" end
  return isChar(key) and settle_chars[key] ~= nil
end

local function promptKey(key, text)
  local p = st.prompt
  if p.kind ~= "rename" then
    st.prompt = nil
    if key ~= "y" and key ~= "Y" then
      return setNotice(string.format("#%d left as it is", p.id))
    end
    if p.kind == "stop" then return stopSession(p.id) end
    if p.kind == "stop_restart" then return stopAndRestartSession(p.id) end
    return restartSession(p.id)
  end
  if key == "Enter" then
    st.prompt = nil
    return renameSession(p.id, st.entry)
  elseif key == "Esc" then
    st.prompt = nil
  elseif key == "Backspace" then
    st.entry = st.entry:sub(1, -2)
  elseif key == "Ctrl-U" then
    st.entry = ""
  else
    -- Names are ASCII.
    local add = text or (key == "Space" and " ") or (isChar(key) and key) or ""
    for i = 1, #add do
      local b = add:byte(i)
      if b >= 0x20 and b < 0x7f and #st.entry < info.max_name then st.entry = st.entry .. string.char(b) end
    end
  end
end

local function filterKey(key, text)
  local pos = position()
  if key == "Enter" or key == "Down" then
    st.filtering = false
    if key == "Down" then move(1) end
  elseif key == "Up" then
    move(-1)
  elseif key == "Esc" then
    st.filtering = false
    st.filter = ""
    applyFilter(pos)
  elseif key == "Backspace" then
    if st.filter ~= "" then
      st.filter = st.filter:sub(1, (utf8.offset(st.filter, -1) or 1) - 1)
      applyFilter(pos)
    end
  elseif key == "Ctrl-U" then
    st.filter = ""
    applyFilter(pos)
  else
    local add = text or (key == "Space" and " ") or (isChar(key) and key) or ""
    local clean = {}
    for _, cp in utf8.codes(add, true) do
      if cp >= 0x20 and cp ~= 0x7f then clean[#clean + 1] = utf8.char(cp) end
    end
    if #clean > 0 then
      st.filter = st.filter .. table.concat(clean)
      applyFilter(pos)
    end
  end
end

-- Session `id` as the daemon has it now, with the list read again.
local function freshSession(id)
  local list, last_detached = launcher.sessions()
  if list then
    syncLastDetached(last_detached)
    local pos = position()
    st.sessions = list
    applyFilter(pos)
  end
  return sessionById(id)
end

local function endedSessionIds()
  local ids = {}
  for _, s in ipairs(st.sessions) do
    if s.state ~= "running" then ids[#ids + 1] = s.id end
  end
  return ids
end

-- Keys that do the same in the list and the viewer; whether `key` was one.
local function commonKey(key)
  if key == "Tab" then
    nextMarked(false)
  elseif key == "S-Tab" then
    nextMarked(true)
  elseif key == "a" or key == "A" then
    attachSelected(key == "A")
  elseif key == "-" then
    lastAttached()
  elseif key == "Space" then
    ackSelected()
  elseif key == "y" then
    copySelected()
  elseif key == "I" then
    local s = currentSession()
    if s then st.inspect = s.id end
  elseif key == "P" then
    replaySelected()
  elseif key == "D" and not st.only then
    if now() < st.guard_until then return true end
    local ids = endedSessionIds()
    if #ids == 0 then
      local list, last_detached = launcher.sessions()
      if list then
        syncLastDetached(last_detached)
        local pos = position()
        st.sessions = list
        applyFilter(pos)
        ids = endedSessionIds()
      end
    end
    if #ids == 0 then
      setNotice("no ended sessions to remove")
    else
      pruneSessions(ids)
    end
  elseif key == "x" or key == "d" or key == "r" then
    -- Keys typed for what was on the screen before.
    if now() < st.guard_until then return true end
    local r = current()
    if not r then return true end
    if r.g then
      groupNotice(r.g)
      return true
    end
    local s = r.s
    -- The list may be briefly stale: re-read before destructive action.
    if (key == "x") ~= (s.state == "running") then s = freshSession(s.id) or s end
    if key == "x" then
      if s.state == "running" then st.prompt = {kind = "stop", id = s.id} else setNotice(string.format("#%d has ended already; d removes it", s.id)) end
    elseif key == "d" then
      if s.state == "running" then setNotice(string.format("#%d is running; x stops it first", s.id)) else removeSession(s.id) end
    elseif s.read_only or s.transport == "bridge" then
      setNotice(string.format("#%d is %s and cannot be restarted", s.id, s.transport == "bridge" and "a bridge session" or "read-only"))
    elseif s.state == "running" then
      st.prompt = {kind = "stop_restart", id = s.id}
    else
      st.prompt = {kind = "restart", id = s.id}
    end
  elseif key == "R" then
    local s = currentSession()
    if not s then return true end
    st.entry = s.name or ""
    st.prompt = {kind = "rename", id = s.id}
  elseif key == "o" then
    openHistory()
  elseif key == "s" and not st.only then
    openMenu()
  elseif key == "?" then
    st.help = true
  else
    return false
  end
  return true
end

local function listKey(key)
  local height = math.max(1, listHeight())
  if key == "Up" or key == "k" or key == "WheelUp" then
    move(-1)
  elseif key == "Down" or key == "j" or key == "WheelDown" then
    move(1)
  elseif key == "PgUp" then
    move(-height)
  elseif key == "PgDn" then
    move(height)
  elseif key == "Home" or key == "g" then
    move(-#st.rows)
  elseif key == "End" or key == "G" then
    move(#st.rows)
  elseif key == "Enter" or key == "v" then
    local r = current()
    if r and r.g then return attachSelected(false) end
    view()
  elseif key == "n" and not st.only then
    newShell()
  elseif key == "Esc" then
    -- Only q quits: Esc is too easily pressed for something else.
    if st.filter ~= "" then
      local pos = position()
      st.filter = ""
      applyFilter(pos)
    end
  elseif key == "q" then
    launcher.quit(0)
  elseif key == "i" then
    st.preview_on = not st.preview_on
  elseif key == "/" then
    st.filtering = true
  end
end

local function viewKey(key)
  if key == "Up" or key == "Left" or key == "k" or key == "h" or key == "p" then
    move(-1)
  elseif key == "Down" or key == "Right" or key == "j" or key == "l" or key == "n" then
    move(1)
  elseif key == "Home" then
    move(-#st.rows)
  elseif key == "End" then
    move(#st.rows)
  elseif key == "Enter" then
    local s = currentSession()
    if s then attachSelected(s.writer ~= nil or st.offer_force == s.id) end
  elseif key == "Esc" or key == "Backspace" or key == "q" then
    back()
  elseif key == "i" then
    st.overlay_pinned = not st.overlay_pinned
    st.overlay_until = 0
  elseif key == "/" and not st.only then
    back()
    st.filtering = true
  end
end

local function onKey(key, text)
  if info.no_keys then
    if key == info.detach_key then launcher.quit(0) end
    return
  end
  -- Keys typed for the session that just had the terminal only move
  -- around meanwhile; a Ctrl-C meant for it does not quit.
  if now() < st.settle_until and not isSettle(key) then return end
  if key == "Ctrl-C" then return launcher.quit(130) end
  if st.help then
    st.help = false
    return
  end
  if st.inspect then
    st.inspect = nil
    return
  end
  -- Too small to show anything: only quitting works.
  if tooSmall() then
    if key == "q" then launcher.quit(0) end
    return
  end
  local wheel = key == "WheelUp" or key == "WheelDown"
  if st.prompt then
    if not wheel then promptKey(key, text) end
    return
  end
  if st.filtering then
    if not wheel then filterKey(key, text) end
    return
  end
  if text then return end
  if st.mode == "view" and key == info.detach_key then return back() end
  if wheel then
    if st.mode == "list" then listKey(key) end
    return
  end
  if commonKey(key) then return end
  if st.mode == "list" then listKey(key) else viewKey(key) end
end

-- A click selects a row, a second one on it opens the viewer (or attaches a group).
local function onClick(row)
  if now() < st.settle_until or st.help or st.inspect or st.prompt or st.filtering or st.mode ~= "list" or tooSmall() then return end
  local at = row - 3
  if at < 0 or at >= listHeight() or st.scroll + at >= #st.rows then return end
  local key = st.rows[st.scroll + at + 1].key
  local again = st.last_click.key == key and now() - st.last_click.at < double_ms
  select(key)
  st.last_click = {key = key, at = now()}
  if again then
    st.last_click = {key = nil, at = 0}
    local r = current()
    if r and r.g then
      attachSelected(false)
    else
      view()
    end
  end
end

wisp.action("key", function(ev)
  if ev.source == "click" then
    if ev.row then onClick(ev.row) end
  else
    onKey(ev.key, ev.text)
  end
  relayout()
end)
wisp.bind("*", "key")

-- The start menu's choice, from the view's palette.
wisp.action("start_entry", function(ev)
  local e = ev.arg and st.start_entries[ev.arg]
  if e then startEntry(e) end
  relayout()
end)

-- Live refresh when the daemon's events stream reports any state change.
wisp.action("daemon_event", function()
  refresh()
end)

-- ---- running -----------------------------------------------------------------

-- The overlay and notices expire, the window may change size, and the
-- viewer acks what it showed.
wisp.every(250, function()
  ackViewed()
  relayout()
end)
wisp.every(age_ms, refresh)

if info.nested then
  setNotice(string.format("this terminal is wisp session #%d; an attach around it takes %s first (-k sets another key)", info.nested, info.detach_key))
end
relayout()
refresh()
