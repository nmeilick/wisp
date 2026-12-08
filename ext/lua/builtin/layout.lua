-- The built-in layout of a group's view: the running members side by
-- side, stacked, or as tiles, each framed, or the member with the keyboard
-- alone (zoom, the start). The view's menu keys | - t z and the palette run
-- its actions; it places members again when they come and go and when the
-- area changes, and computes every rectangle before it places any, so each
-- session is resized once per change.

local mode = nil   -- nil (zoom), "vertical", "horizontal", or "tiles"
local placed = {}  -- the members it placed, by name
local last = ""    -- what it placed last: the mode, the area, and the members

-- The members that run, in the group's order.
local function running()
  local out = {}
  for _, name in ipairs(wisp.members()) do
    local st = wisp.status(name)
    if st and (st.state == "running" or st.state == "pending") then out[#out + 1] = name end
  end
  return out
end

-- Cuts `whole` cells into `n` parts that cover it exactly: the start and
-- size of part i, counted from 0.
local function part(whole, n, i)
  local a, b = i * whole // n, (i + 1) * whole // n
  return a, b - a
end

-- The rectangles of n members in an area of cols by rows, 1-based.
local function rects(n, cols, rows)
  local out = {}
  if mode == "vertical" then
    for i = 0, n - 1 do
      local x, w = part(cols, n, i)
      out[#out + 1] = {col = x + 1, row = 1, cols = w, rows = rows}
    end
  elseif mode == "horizontal" then
    for i = 0, n - 1 do
      local y, h = part(rows, n, i)
      out[#out + 1] = {col = 1, row = y + 1, cols = cols, rows = h}
    end
  else
    local across = math.ceil(math.sqrt(n))
    local down = math.ceil(n / across)
    for i = 0, n - 1 do
      local r, c = i // across, i % across
      -- The last row's tiles share its width.
      local inRow = (r == down - 1) and (n - across * (down - 1)) or across
      local x, w = part(cols, inRow, c)
      local y, h = part(rows, down, r)
      out[#out + 1] = {col = x + 1, row = y + 1, cols = w, rows = h}
    end
  end
  return out
end

local function apply()
  local list = running()
  local a = wisp.area()
  local sig = (mode or "zoom") .. " " .. a.cols .. "x" .. a.rows .. " " .. table.concat(list, ",")
  if sig == last then return end
  last = sig
  local keep, want = {}, {}
  if mode and #list >= 2 then
    local rs = rects(#list, a.cols, a.rows)
    local fits = true
    for _, r in ipairs(rs) do
      -- A frame and a cell of terminal at least.
      if r.cols < 4 or r.rows < 3 then fits = false end
    end
    if fits then
      for i, name in ipairs(list) do want[name] = rs[i] end
    end
  end
  for name, r in pairs(want) do
    if wisp.place(name, r, {frame = true}) then keep[name] = true end
  end
  for name in pairs(placed) do
    if not keep[name] then wisp.unplace(name) end
  end
  placed = keep
end

local function set(m)
  return function()
    mode = m
    apply()
  end
end

wisp.action("layout_vertical", set("vertical"), {desc = "members side by side", palette = "Layout: side by side"})
wisp.action("layout_horizontal", set("horizontal"), {desc = "members stacked", palette = "Layout: stacked"})
wisp.action("layout_tiles", set("tiles"), {desc = "members as tiles", palette = "Layout: tiles"})
wisp.action("layout_zoom", set(nil), {desc = "the member with the keyboard alone", palette = "Layout: zoom"})

for _, ev in ipairs({"added", "removed", "ended", "status", "area"}) do
  wisp.on(ev, function() if mode then apply() end end)
end
