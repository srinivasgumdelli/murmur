"use strict";

// The session cookie is HttpOnly. State-changing requests prove they come
// from this page by sending the CSRF token the server rendered into it. The
// token is never stored in a cookie.
const csrfToken = document.getElementById("consent")?.dataset.csrf || "";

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
    window.location.reload();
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
    const body = { request: request.dataset.request };
    const adminKey = document.getElementById("approve-key");
    if (action === "approve") {
      body.agent = document.getElementById("agent-name").value.trim();
      // Binding to an existing agent needs the second confirmation, and only
      // for the name the page checked.
      const bind = document.getElementById("bind-existing");
      body.bind_existing = Boolean(bind?.checked) && body.agent === request.dataset.checkedName;
      // The key goes only into this request and is cleared from the field.
      body.admin_key = adminKey.value;
    }
    adminKey.value = "";
    try {
      const out = await send("POST", `/oauth/consent/${action}`, body);
      form.hidden = true;
      result.textContent = action === "approve"
        ? `Approved. The client now acts as ${out.agent}. Returning to the client.`
        : "Denied. Returning to the client.";
      result.hidden = false;
      window.location.assign(out.redirect_to);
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
