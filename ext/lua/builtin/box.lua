-- The built-in box script: the frame of a box for groups whose scripts
-- draw none. The view paints the program area and the shadow; this draws
-- the frame, its title, the state, and the count. The frame shows where
-- the keys are: in the accent while the box has them, a pill while it
-- waits, and dashed and muted while it is set aside.

-- Text cut to `max` cells, with "…" where it was cut.
local function fit(c, text, max)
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

-- Write at column x, counted from 0; returns the column after it.
local function put(c, y, x, text, tone)
  return c:text(y, x + 1, text, tone) - 1
end

-- The parts of one edge: each {text, tone} from the left, and `right` at
-- the right end, over the line the frame drew.
local function edge(c, y, parts, right, line)
  local w = c.cols
  if w < 2 then return end
  local limit = w - 2
  if right then
    local rw = c:width(right)
    if limit >= 2 + rw + 2 then
      local at = limit - rw - 1
      put(c, y, at - 1, " ", line)
      put(c, y, at, right, line)
      put(c, y, at + rw, " ", line)
      limit = at - 2
    end
  end
  local col = 2
  for i, part in ipairs(parts) do
    if col + 2 >= limit then break end
    if i > 1 then col = col + 1 end
    local pill = part[2]:find("pill_", 1, true)
    if not pill then put(c, y, col, " ", line) end
    local text = fit(c, part[1], limit - col - 2)
    if pill then text = " " .. text .. " " end
    local stop = put(c, y, pill and col or col + 1, text, part[2])
    if not pill then put(c, y, stop, " ", line) end
    col = stop + 1
  end
end

wisp.box_frame(function(c, box)
  local aside = box.phase == "aside"
  local line = aside and "muted" or "state"
  c:box(1, 1, c.rows, c.cols, line, aside and "dashed" or "rounded")
  local title = {box.title, aside and "muted+bold" or "bold"}
  if not box.state then
    edge(c, 1, {title}, nil, line)
    return
  end
  local word = {box.state, "state_bold"}
  if box.state:find("wait", 1, true) then
    word = {box.state, "pill_warn"}
  elseif box.state:find("asleep", 1, true) then
    word = {box.state, "muted"}
  end
  -- On a narrow border the frozen time goes first, then the key hint
  -- shrinks, then the count; the title is cut last.
  local w = c.cols
  local level = 0
  while level < 3 do
    local top = 4 + c:width(box.title) + 2 + (box.count and c:width(box.count) + 3 or 0)
    local hint = level >= 2 and box.short_hint or box.hint
    local bottom = 4 + c:width(box.state) + 2 + ((level < 1 and box.behind) and c:width(box.behind) + 3 or 0) +
      (hint and c:width(hint) + 3 or 0)
    if top <= w and bottom <= w then break end
    level = level + 1
  end
  edge(c, 1, {title}, level < 3 and box.count or nil, line)
  local parts = {word}
  if level < 1 and box.behind then parts[2] = {box.behind, "muted"} end
  edge(c, c.rows, parts, level >= 2 and box.short_hint or box.hint, line)
end)
