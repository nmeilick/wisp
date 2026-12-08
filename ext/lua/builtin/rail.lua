-- The built-in side rail of a group's view: a band at the left that lists
-- the members with their state, the one with the keyboard marked. It is 18
-- columns wide, or 3 columns of icons (number and state) in a window
-- narrower than 100 columns. A click on a member gives it the keyboard.
-- The view's menu key g and the palette show and hide it; it starts hidden.

local wide_cols, narrow_cols, narrow_below = 18, 3, 100

local band = nil
local narrow = nil

local function isNarrow()
  local cols = wisp.window()
  return cols < narrow_below
end

-- A member's state: a word, its tone, and an icon.
local function state(st)
  if not st then return "gone", "muted", wisp.icon("dot") end
  if st.state ~= "running" and st.state ~= "pending" then
    local code = st.process and st.process.exit and st.process.exit.code
    if code == 0 then return "done", "muted", wisp.icon("ok") end
    if code then return "failed " .. code, "error", wisp.icon("fail") end
    return "ended", "muted", wisp.icon("dot")
  end
  if st.hidden_input then return "password?", "attention", wisp.icon("masked") end
  if type(st.attention) == "string" then return st.attention, "attention", wisp.icon("attention") end
  if st.idle then return "quiet", "muted", wisp.icon("dot") end
  return "running", "plain", wisp.icon("prompt")
end

-- Text cut to `max` cells, with "…" where it was cut.
local function fit(c, text, max)
  if max <= 0 then return "" end
  if c:width(text) <= max then return text end
  local out, used = {}, 0
  for _, cp in utf8.codes(text, true) do
    local ch = utf8.char(cp)
    local w = c:width(ch)
    if used + w > max - 1 then break end
    out[#out + 1] = ch
    used = used + w
  end
  return table.concat(out) .. "…"
end

local function draw(c)
  c:fill(1, 1, c.rows, c.cols, "surface_alt")
  local front = wisp.focused()
  local row = 1
  if not narrow then
    c:text(1, 2, fit(c, "members", c.cols - 2), "surface_alt+muted+bold")
    row = 2
  end
  for _, name in ipairs(wisp.members()) do
    if row > c.rows then break end
    local st = wisp.status(name)
    local word, tone, icon = state(st)
    local here = name == front
    local base = here and "selection" or "surface_alt"
    c:fill(row, 1, 1, c.cols, base)
    if here then c:text(row, 1, wisp.icon("edge"), base .. "+accent") end
    if narrow then
      local n = st and st.number and tostring(st.number) or "?"
      if #n > 1 then n = string.sub(name, 1, 1) end
      c:text(row, 2, n, base .. (here and "+accent+bold" or ""), "rail_focus", name)
      c:text(row, 3, icon, base .. "+" .. tone, "rail_focus", name)
    else
      local ww = c:width(word)
      local nameMax = c.cols - 3 - ww - 1
      if nameMax < 4 then
        word, ww, nameMax = "", 0, c.cols - 3
      end
      c:text(row, 3, fit(c, name, nameMax), base .. (here and "+bold" or ""), "rail_focus", name)
      if ww > 0 then c:text(row, c.cols - ww, word, base .. "+" .. tone, "rail_focus", name) end
    end
    row = row + 1
  end
end

local function open()
  narrow = isNarrow()
  band = wisp.band{edge = "left", size = narrow and narrow_cols or wide_cols}
  band:draw(draw)
end

local function close()
  if band then band:close() end
  band = nil
end

wisp.action("rail_toggle", function()
  if band then close() else open() end
end, {desc = "show or hide the side rail", palette = "Rail: show or hide"})

wisp.action("rail_focus", function(ev)
  if ev.arg then wisp.focus(ev.arg) end
end)

-- A window that crosses the narrow width takes the other rail.
wisp.on("area", function()
  if band and isNarrow() ~= narrow then
    close()
    open()
  end
end)

-- Member changes and focus moves redraw the rail (every callback does).
for _, ev in ipairs({"added", "removed", "ended", "status", "idle", "active", "focus"}) do
  wisp.on(ev, function() end)
end
