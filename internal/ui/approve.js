"use strict";

// The session cookie is HttpOnly. State-changing requests prove they come
// from this page by sending the CSRF token the server rendered into it. The
// token is never stored in a cookie.
const csrfToken = document.getElementById("approve")?.dataset.csrf || "";

async function send(method, path, body) {
  const options = { method, cache: "no-store", redirect: "error", headers: { "X-Murmur-CSRF": csrfToken } };
  if (body !== undefined) {
    options.headers["Content-Type"] = "application/json";
    options.body = JSON.stringify(body);
  }
  const response = await fetch(path, options);
  if (!response.ok) {
    const error = new Error((await response.text()).trim() || `HTTP ${response.status}`);
    error.status = response.status;
    throw error;
  }
  return response.status === 204 ? null : response.json();
}

const signOut = document.getElementById("sign-out");
signOut?.addEventListener("click", async () => {
  signOut.disabled = true;
  try {
    await send("DELETE", "/operator/session");
  } finally {
    window.location.assign("/approve");
  }
});

const request = document.getElementById("request");
if (request) {
  const form = document.getElementById("decision");
  const result = document.getElementById("result");
  const error = document.getElementById("error");
  const buttons = [...form.querySelectorAll("button")];
  const decide = async (action) => {
    error.hidden = true;
    for (const button of buttons) button.disabled = true;
    const body = { user_code: request.dataset.code };
    const adminKey = document.getElementById("approve-key");
    if (action === "approve") {
      body.prefix = document.getElementById("prefix").value.trim();
      // The key goes only into this request and is cleared from the field.
      body.admin_key = adminKey.value;
    }
    adminKey.value = "";
    try {
      const out = await send("POST", `/device/${action}`, body);
      form.hidden = true;
      result.textContent = action === "approve"
        ? `Approved. The machine may now claim names starting with ${out.prefix}. It picks up its credential on its next poll.`
        : "Denied. The machine's request was refused.";
      result.hidden = false;
    } catch (failure) {
      error.textContent = failure.message;
      error.hidden = false;
      for (const button of buttons) button.disabled = false;
    }
  };
  // Approve and Deny are plain buttons and the key field has no name, so no
  // native form submission can carry the admin key, even without this script.
  form.addEventListener("submit", event => event.preventDefault());
  document.getElementById("approve-button").addEventListener("click", () => decide("approve"));
  document.getElementById("deny").addEventListener("click", () => decide("deny"));
}
