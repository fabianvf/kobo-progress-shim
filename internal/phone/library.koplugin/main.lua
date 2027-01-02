--[[--
Connects KOReader to the library. The first start fills in KOReader's own Progress
sync and OPDS catalog from login.lua, and from then on the books on Currently Reading
and Next Up are fetched whenever Wi-Fi is up. It never deletes a book, and never
fetches one twice, so a book deleted here stays deleted.
--]]

local DataStorage = require("datastorage")
local Device = require("device")
local InfoMessage = require("ui/widget/infomessage")
local JSON = require("json")
local LuaSettings = require("luasettings")
local NetworkMgr = require("ui/network/manager")
local UIManager = require("ui/uimanager")
local WidgetContainer = require("ui/widget/container/widgetcontainer")
local ffiutil = require("ffi/util")
local http = require("socket.http")
local lfs = require("libs/libkoreader-lfs")
local logger = require("logger")
local ltn12 = require("ltn12")
local md5 = require("ffi/sha2").md5
local socket = require("socket")
local socketutil = require("socketutil")
local util = require("util")

local EVERY = 15 * 60 -- seconds between fetches nobody asked for
local OWN_KOSYNC_FILE = 20260623 -- KOReader's migration that gave Progress sync its own settings file

-- KOReader makes a new Library each time a book opens or closes, so what has to
-- outlast that is kept here.
local job            -- the fetch that's running
local last_try = 0
local told = {}      -- messages already shown since KOReader started

local Library = WidgetContainer:extend{
    name = "library",
    settings_file = DataStorage:getSettingsDir() .. "/library.lua",
}

local function tell(text, timeout)
    UIManager:show(InfoMessage:new{ text = text, timeout = timeout })
end

local function tell_once(text)
    if not told[text] then
        told[text] = true
        tell(text)
    end
end

function Library:init()
    local ok, login = pcall(dofile, self.path .. "/login.lua")
    if not ok or type(login) ~= "table" then
        logger.warn("Library: no login.lua")
        return
    end
    self.login = login
    self.settings = LuaSettings:open(self.settings_file)
    self.folder = self.settings:readSetting("folder") or (Device.home_dir or DataStorage:getFullDataDir()) .. "/Library"
    self.ui.menu:registerToMainMenu(self)
    local who = login.library .. " " .. login.username .. " " .. md5(login.password)
    if self.settings:readSetting("login") ~= who then
        if (tonumber(G_reader_settings:readSetting("last_migration_date")) or 0) < OWN_KOSYNC_FILE then
            UIManager:nextTick(tell_once, "The library needs a newer KOReader. Update KOReader, then start it again.")
            return
        end
        self:connect()
        self.settings:saveSetting("login", who)
        self.settings:saveSetting("folder", self.folder)
        self.settings:flush()
        UIManager:scheduleIn(1, function() self:fetchNow() end)
    else
        self:fetchSoon(2)
    end
end

-- connect fills in KOReader's own settings. A plugin that's already running holds
-- them in memory and would write over the file, so then they're changed there.
function Library:connect()
    util.makePath(self.folder)
    -- KOReader won't sync places by itself unless it may turn Wi-Fi on.
    G_reader_settings:saveSetting("wifi_enable_action", "turn_on")
    for _, key in ipairs{ "home_dir", "download_dir" } do
        if not G_reader_settings:readSetting(key) then G_reader_settings:saveSetting(key, self.folder) end
    end
    G_reader_settings:flush()

    local kosync = self.ui.kosync
    local file = not kosync and LuaSettings:open(DataStorage:getSettingsDir() .. "/kosync.lua")
    local sync = kosync and kosync.settings or file:readSetting("settings", {})
    sync.custom_server = self.login.library .. "/sync"
    sync.username = self.login.username
    sync.userkey = md5(self.login.password)
    sync.auto_sync = true
    sync.sync_forward = 2     -- go to a newer place without asking
    sync.sync_backward = 3    -- never to an older one
    sync.checksum_method = 0  -- the library knows a book by its contents
    if file then file:flush() else kosync.settings_obj:flush() end

    local opds = self.ui.opds
    if opds then opds:loadSettings() end
    file = not opds and LuaSettings:open(DataStorage:getSettingsDir() .. "/opds.lua")
    local servers = opds and opds.servers or file:readSetting("servers", {})
    local entry
    for _, server in ipairs(servers) do
        if server.title == "Library" then entry = server end
    end
    if not entry then
        entry = { title = "Library" }
        table.insert(servers, 1, entry)
    end
    entry.url = self.login.library .. "/books"
    entry.username, entry.password = self.login.username, self.login.password
    if opds then file = opds.settings end
    file:flush()
end

function Library:addToMainMenu(items)
    items.library = {
        text = "Library",
        sorting_hint = "tools",
        sub_item_table = {
            {
                text = "Get new books now",
                callback = function() self:fetchNow() end,
            },
            {
                text = "Find more books in the catalog",
                enabled_func = function() return self.ui.opds ~= nil and self.ui.document == nil end,
                callback = function() self.ui.opds:onShowOPDSCatalog() end,
            },
        },
    }
end

function Library:fetchNow()
    NetworkMgr:runWhenOnline(function()
        tell("Looking for new books…", 3)
        self:fetch(true)
    end)
end

function Library:fetchSoon(seconds)
    if not self.login then return end
    UIManager:scheduleIn(seconds, function()
        if os.time() - last_try >= EVERY and NetworkMgr:isConnected() then self:fetch(false) end
    end)
end

function Library:onNetworkConnected() self:fetchSoon(2) end
function Library:onResume() self:fetchSoon(10) end -- Wi-Fi takes a moment to come back

-- get is one request. It returns the status, or nil and what went wrong, with the
-- answer going to sink.
local function get(login, path, sink, block, total)
    socketutil:set_timeout(block, total)
    local code, headers, status = socket.skip(1, http.request{
        url = login.library .. path,
        headers = { ["Accept-Encoding"] = "identity" },
        user = login.username,
        password = login.password,
        sink = sink,
    })
    socketutil:reset_timeout()
    if type(code) ~= "number" then return nil, tostring(status or code) end
    return code, headers
end

-- download leaves a file at path only if all of it arrived.
local function download(login, book, path)
    local part = path .. ".part"
    local file, problem = io.open(part, "wb")
    if not file then return nil, problem end
    -- The library can take a minute to prepare a book nobody has had before.
    local code, headers = get(login, book.file, ltn12.sink.file(file), 120, -1)
    local size = lfs.attributes(part, "size") or 0
    if code == 200 and size > 0 and size == (tonumber(headers["content-length"]) or size) then
        return os.rename(part, path)
    end
    os.remove(part)
    return nil, code and "status " .. code or headers
end

-- work runs in a copy of KOReader, so pages still turn while books arrive.
local function work(login, folder, have)
    local out = { got = {}, new = 0 }
    local body = {}
    local code, problem = get(login, "/books/kindle", ltn12.sink.table(body), 15, 60)
    if code ~= 200 then
        out.refused = code == 401
        out.problem = code and "status " .. code or problem
        return out
    end
    local ok, list = pcall(JSON.decode, table.concat(body), JSON.decode.simple)
    if not ok or type(list) ~= "table" or type(list.books) ~= "table" then
        out.problem = "an answer that isn't the library's"
        return out
    end
    out.notice = list.notice
    util.makePath(folder)
    for _, book in ipairs(list.books) do
        if not have[book.id] then
            -- The name KOReader's catalog would give it, so neither fetches the other's again.
            local path = folder .. "/" .. util.getSafeFilename(book.author .. " - " .. book.title .. ".epub", folder)
            if lfs.attributes(path, "mode") == "file" then
                table.insert(out.got, book.id)
            else
                local done, why = download(login, book, path)
                if done then
                    table.insert(out.got, book.id)
                    out.new = out.new + 1
                else
                    out.problem = why
                end
            end
        end
    end
    return out
end

local function finish(out, asked)
    local settings = LuaSettings:open(Library.settings_file)
    local have = settings:readSetting("have", {})
    for _, id in ipairs(out.got or {}) do have[id] = true end
    settings:flush()
    if out.problem then logger.warn("Library:", out.problem) end

    if out.refused then
        tell_once("The library doesn't accept this login any more. Get the plugin again from the library's setup page.")
    elseif out.notice and out.notice ~= "" then
        tell_once(out.notice)
    end
    local new = out.new or 0
    if new > 0 then
        local FileManager = require("apps/filemanager/filemanager")
        if FileManager.instance then FileManager.instance:onRefresh() end
        tell(new == 1 and "1 new book from the library." or new .. " new books from the library.", 5)
    elseif asked and out.problem and not out.refused then
        tell("The library couldn't be reached. Check Wi-Fi and try again.")
    elseif asked and not out.problem then
        tell("No new books.", 3)
    end
end

function Library:fetch(asked)
    if job then
        job.asked = job.asked or asked
        return
    end
    last_try = os.time()
    local login, folder = self.login, self.folder
    local have = LuaSettings:open(self.settings_file):readSetting("have", {})
    local pid, from = ffiutil.runInSubProcess(function(_, to)
        local ok, out = pcall(work, login, folder, have)
        if not ok then out = { problem = tostring(out) } end
        ffiutil.writeToFD(to, JSON.encode(out), true)
    end, true)
    if not pid then
        logger.warn("Library: couldn't start fetching")
        return
    end
    job = { asked = asked }
    local function check()
        local done = ffiutil.isSubProcessDone(pid)
        if not done and ffiutil.getNonBlockingReadSize(from) == 0 then
            UIManager:scheduleIn(1, check)
            return
        end
        local ok, out = pcall(JSON.decode, ffiutil.readAllFromFD(from), JSON.decode.simple)
        if not done then ffiutil.isSubProcessDone(pid, true) end
        local was = job
        job = nil
        finish(ok and type(out) == "table" and out or { problem = "fetching stopped early" }, was.asked)
    end
    UIManager:scheduleIn(1, check)
end

return Library
