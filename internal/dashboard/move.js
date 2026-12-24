"use strict";
// The dashboard moved from this loopback IP address to localhost, where a
// passkey can be used. Nothing stays behind: older versions kept the owner's
// credential in this origin's storage, and `spyder dashboard` opens this
// address so that it is deleted. The one-time code the command puts in the
// fragment goes along (both origins are the daemon's, and it works once);
// a credential in the fragment, as old versions put it there, does not.
try { for (const k of ["spyder-local-auth", "spyder-session", "spyder-passkey"]) localStorage.removeItem(k); } catch (e) {}
const rest = location.hash.slice(1).split("&").filter(p => p && !/^auth=/.test(p)).join("&");
const there = "http://localhost:" + location.port + location.pathname + location.search + (rest && "#" + rest);
document.getElementById("there").href = there;
location.replace(there);
