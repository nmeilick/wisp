-- The built-in assistant script. It shows the open suggestion of an
-- assistant for the session in front, with keys that accept it (paste it
-- at the cursor with the person's own rights) or dismiss it, binds a key
-- that pauses and resumes the session's assistants, and shows a badge
-- while they are paused. Drawn views pass function keys and Ctrl chords
-- to extensions; accept and dismiss are bound only while a suggestion is
-- open. An optional module assistant_keys returns other keys, false for
-- none: {accept = "F9", dismiss = "F10", pause = false}.

local keys = {accept = "F9", dismiss = "F10", pause = "F12"}
do
  local ok, custom = pcall(require, "assistant_keys")
  if ok and type(custom) == "table" then
    for k in pairs(keys) do
      if custom[k] ~= nil then keys[k] = custom[k] end
    end
  end
end
local bar, badge
local bound = false

-- The assistant part of a status table; empty when the session has none.
local function assistant(st)
  return st and st.assistant or {}
end

-- The status of the member in front: the focused one in a group's view,
-- or the one session.
local function front()
  local m, kind = wisp.focused()
  if kind == "member" and m and m ~= "" then
    local st = wisp.status(m)
    if st then return st end
  end
  return wisp.status()
end

-- One line of text: control characters cannot reach the screen.
local function oneLine(s)
  return (s:gsub("[%c]", " "))
end

local function drawBar(c)
  local sg = assistant(front()).suggestion
  if not sg then return end
  local hint = " "
  if keys.accept then hint = hint .. keys.accept .. " accept " end
  if keys.dismiss then hint = hint .. (keys.accept and "· " or "") .. keys.dismiss .. " dismiss " end
  local who = (sg.by and sg.by ~= "") and sg.by or "assistant"
  local room = c.cols - c:width(hint) - 2
  local col = c:text(1, 1, " " .. who .. " suggests: ", "accent+bold")
  c:text(1, col, wisp.truncate(oneLine(sg.text), math.max(room - col, 1), "…"), "bold")
  c:text(1, c.cols - c:width(hint) + 1, hint, "dim")
end

local function drawBadge(c)
  c:text(1, 1, " assistants paused ", "inverse+attention")
end

local function refresh()
  local st = front()
  local a = assistant(st)
  local show = a.suggestion ~= nil and wisp.keyboard
  if show and not bar then
    bar = wisp.layer{anchor = "top", cols = "100%", rows = 1, z = 3}
    bar:draw(drawBar)
  elseif not show and bar then
    bar:close()
    bar = nil
  end
  if show ~= bound then
    if keys.accept then wisp.bind(keys.accept, show and "assistant.accept" or nil) end
    if keys.dismiss then wisp.bind(keys.dismiss, show and "assistant.dismiss" or nil) end
    bound = show
  end
  if a.paused and not badge then
    badge = wisp.layer{anchor = "top-right", cols = 19, rows = 1, z = 4}
    badge:draw(drawBadge)
  elseif not a.paused and badge then
    badge:close()
    badge = nil
  end
end

wisp.action("assistant.accept", function()
  local st = front()
  local sg = assistant(st).suggestion
  if not sg then return end
  if wisp.input(st.member, {paste = sg.text}) then
    -- Withdraw only what was typed: a proposal replaced meanwhile stays.
    local now = assistant(wisp.status(st.member)).suggestion
    if now and now.at == sg.at then wisp.suggest(st.member, nil) end
  end
  refresh()
end, {desc = "paste the assistant's suggestion at the cursor"})

wisp.action("assistant.dismiss", function()
  local st = front()
  if st then wisp.suggest(st.member, nil) end
  refresh()
end, {desc = "dismiss the assistant's suggestion"})

wisp.action("assistant.pause", function()
  local st = front()
  if st then wisp.pause(st.member, not assistant(st).paused) end
  refresh()
end, {desc = "pause or resume the session's assistants"})

if keys.pause then wisp.bind(keys.pause, "assistant.pause") end
wisp.on("status", refresh)
wisp.on("added", refresh)
wisp.on("focus", refresh)
refresh()
