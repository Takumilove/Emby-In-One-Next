-- fix_emby_token.lua
-- Clear injected local gateway token headers when Hills Lite plays a direct upstream URL with api_key=.
mp.add_hook("on_load", 10, function()
    local path = mp.get_property("path", "")
    if path and path:find("api_key=") then
        mp.set_property("http-header-fields", "")
    end
end)
