// Passkeys are the one thing a page cannot do without a script. Each form marked data-passkey
// asks the server what to sign, lets the browser sign it, and then submits as any other form.
// The forms stay hidden where passkeys do not work, and the code by email remains.
const supported = window.PublicKeyCredential?.parseRequestOptionsFromJSON;

const problems = {
  NotAllowedError: "That was cancelled, or took too long. Try again.",
  InvalidStateError: "This device already has a passkey for your account.",
};

async function sign(form) {
  const answer = await fetch(form.dataset.options, { method: "POST" });
  if (!answer.ok) throw new Error(`options: ${answer.status}`);
  const { publicKey } = await answer.json();
  return form.dataset.passkey === "create"
    ? navigator.credentials.create({ publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(publicKey) })
    : navigator.credentials.get({ publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(publicKey) });
}

for (const form of supported ? document.querySelectorAll("form[data-passkey]") : []) {
  form.hidden = false;
  const button = form.querySelector("button");
  const problem = form.querySelector("[role=alert]");
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    button.disabled = true;
    problem.textContent = "";
    try {
      form.elements.answer.value = JSON.stringify(await sign(form));
      form.submit();
    } catch (error) {
      problem.textContent = problems[error.name] ?? "That did not work. Reload the page and try again.";
      button.disabled = false;
    }
  });
}
