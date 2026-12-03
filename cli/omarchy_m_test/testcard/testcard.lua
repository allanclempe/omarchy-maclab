-- omarchy-m-test: once mpv shows the test card, screenshot the screen with grim, then quit.
-- OMT_SHOT is the PNG to write, OMT_OUTPUT the screen, OMT_LAYERS and OMT_MONITORS optional
-- paths to record hyprctl's layer surfaces and monitor geometry right before grim runs
-- (see video-card.sh for exit codes).
local shot, output = os.getenv("OMT_SHOT"), os.getenv("OMT_OUTPUT")
local layers_path, monitors_path = os.getenv("OMT_LAYERS"), os.getenv("OMT_MONITORS")
local shown = false

local function dump_hyprctl(path, args)
  if not path or path == "" then return end
  local res = mp.command_native({
    name = "subprocess", args = args,
    playback_only = false, capture_stdout = true, capture_stderr = true,
  })
  if res.status == 0 and res.stdout then
    local f = io.open(path, "w")
    if f then
      f:write(res.stdout)
      f:close()
    end
  end
end

mp.register_event("playback-restart", function()
  if shown then return end
  shown = true
  -- Leave time for the fullscreen animation and the first frame to reach the screen.
  mp.add_timeout(1.5, function()
    dump_hyprctl(monitors_path, {"timeout", "3", "hyprctl", "-j", "monitors"})
    dump_hyprctl(layers_path, {"timeout", "3", "hyprctl", "-j", "layers"})
    local grim = mp.command_native({
      name = "subprocess", args = {"timeout", "10", "grim", "-s", "0.5", "-o", output, shot},
      playback_only = false, capture_stderr = true,
    })
    if grim.status == 0 then
      mp.msg.info("omarchy-m-test: screenshot taken")
      mp.commandv("quit", "0")
    else
      local why = (grim.stderr or ""):gsub("%s+", " "):gsub("^ ", ""):gsub(" $", "")
      mp.msg.error("omarchy-m-test: grim failed (exit " .. tostring(grim.status) .. ")" .. (why ~= "" and ": " .. why or ""))
      mp.commandv("quit", "6")
    end
  end)
end)

mp.add_timeout(20, function()
  if not shown then
    mp.msg.error("omarchy-m-test: the test card never started playing")
    mp.commandv("quit", "7")
  end
end)
