-- stainich-stream.lua - optional signed-URL verifier for lighttpd (mod_magnet)
--
-- Implements the Stainich signed-URL contract, see docs/signed-urls.md:
--
--   message  = PREFIX .. escaped_path .. "|" .. exp
--   sig      = hex HMAC-SHA256(secret, message)
--   request  GET PREFIX..escaped_path?exp=<unix seconds>&sig=<sig>
--
-- The signature is checked against the raw (still percent-encoded) path, which
-- is exactly what Stainich signed. The file itself is served by mod_staticfile,
-- so Range (206), HEAD, Content-Type, Content-Length and ETag come from
-- lighttpd. Nothing is written anywhere.
--
-- Wiring (the URL conditional decides where this runs):
--
--   $HTTP["url"] =~ "^/stainich-stream/" {
--     webdav.activate = "disable"
--     dir-listing.activate = "disable"
--     magnet.attract-physical-path-to = ( "/etc/lighttpd/stainich-stream.lua" )
--   }
--
-- Keep PREFIX equal to Stainich's stream_sign_path and to the conditional above.

local PREFIX = "/stainich-stream/"

-- Secret material: one line, identical to Stainich's stream_secret_file. The
-- environment override keeps deployments that store it elsewhere simple.
local SECRET_FILE = os.getenv("STAINICH_STREAM_SECRET_FILE") or "/etc/lighttpd/stainich-stream.secret"
local MIN_SECRET_LEN = 16

local r = lighty.r
local resp = r.resp_header

-- Media elements are usually loaded from the Stainich origin, not from here.
resp["Access-Control-Allow-Origin"] = "*"
resp["Access-Control-Allow-Methods"] = "GET, HEAD, OPTIONS"
resp["Access-Control-Allow-Headers"] = "Range, If-Range"
resp["Access-Control-Expose-Headers"] = "Content-Range, Content-Length, Accept-Ranges, ETag"
resp["Access-Control-Max-Age"] = "86400"

local function query_param(name)
  local q = r.req_attr["uri.query"]
  if not q or q == "" then
    return nil
  end
  return string.match("&" .. q, "&" .. name .. "=([^&]*)")
end

local function read_secret()
  local f = io.open(SECRET_FILE, "r")
  if not f then
    return nil
  end
  local s = f:read("*a") or ""
  f:close()
  s = string.gsub(s, "%s+", "")
  if #s < MIN_SECRET_LEN then
    return nil
  end
  return s
end

-- Refuse to serve through a symlink, so a link inside the document root cannot
-- expose a file outside it. Cheap: one readlink per path component.
local function has_symlink(path)
  if type(lighty.c.readlink) ~= "function" then
    return false
  end
  local acc = ""
  for seg in string.gmatch(path, "[^/]+") do
    acc = acc .. "/" .. seg
    if lighty.c.readlink(acc) then
      return true
    end
  end
  return false
end

local method = r.req_attr["request.method"]
if method == "OPTIONS" then
  return 204
end
if method ~= "GET" and method ~= "HEAD" then
  return 405
end

local raw = r.req_attr["uri.path-raw"] or ""
local decoded = r.req_attr["uri.path"] or ""
if string.sub(raw, 1, #PREFIX) ~= PREFIX or string.sub(decoded, 1, #PREFIX) ~= PREFIX then
  return 403
end
local rel_raw = string.sub(raw, #PREFIX + 1)
local rel = string.sub(decoded, #PREFIX + 1)
if rel == "" or rel_raw == "" then
  return 403
end

-- Traversal is refused on both forms: the encoded path is what the signature
-- covers, the decoded path is what the filesystem sees.
local function unsafe(p)
  return string.find(p, "..", 1, true) ~= nil
    or string.find(p, "\\", 1, true) ~= nil
    or string.find(p, "\0", 1, true) ~= nil
    or string.sub(p, 1, 1) == "/"
end
if unsafe(rel) or unsafe(rel_raw) then
  return 403
end

local exp_raw = query_param("exp")
local sig = query_param("sig")
if not exp_raw or not sig then
  return 403
end
if #exp_raw == 0 or #exp_raw > 12 or not string.match(exp_raw, "^%d+$") then
  return 403
end
if #sig ~= 64 or not string.match(sig, "^[0-9a-fA-F]+$") then
  return 403
end
local exp = tonumber(exp_raw)
if not exp or exp < os.time() then
  return 403
end

local secret = read_secret()
if not secret then
  return 500
end
-- lighty.c.hmac returns uppercase hex; compare case-insensitively in constant
-- time via lighty.c.digest_eq.
local expected = lighty.c.hmac("sha256", secret, PREFIX .. rel_raw .. "|" .. exp_raw)
if not expected or not lighty.c.digest_eq(string.lower(sig), string.lower(expected)) then
  return 403
end

local docroot = r.req_attr["physical.doc-root"] or ""
if docroot == "" then
  return 500
end
if docroot ~= "/" then
  docroot = string.gsub(docroot, "/+$", "")
end
local root_prefix = docroot == "/" and "/" or docroot .. "/"

local physical = lighty.c.fspath_simplify(docroot .. "/" .. rel)
if string.sub(physical, 1, #root_prefix) ~= root_prefix then
  return 403
end
if has_symlink(physical) then
  return 403
end
if type(lighty.stat) == "function" then
  local st = lighty.stat(physical)
  if not st or not st.is_file then
    return 404
  end
end

-- Hand the resolved file to mod_staticfile: it does the Range/HEAD work.
r.req_attr["physical.path"] = physical
return 0
