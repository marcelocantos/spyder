"use strict";
// The dashboard moved from this loopback IP address to localhost, where a
// passkey can be used. Nothing that unlocks it goes along or stays behind:
// older versions kept the owner's credential in this origin's storage.
try { for (const k of ["spyder-local-auth", "spyder-session", "spyder-passkey"]) localStorage.removeItem(k); } catch (e) {}
const rest = location.hash.slice(1).split("&").filter(p => p && !/^(auth|ticket)=/.test(p)).join("&");
const there = "http://localhost:" + location.port + location.pathname + location.search + (rest && "#" + rest);
document.getElementById("there").href = there;
location.replace(there);
