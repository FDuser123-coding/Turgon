// slugOf is the connection name the server makes of a person's name for a
// system (pkg/console/connectflow.go slugOf): lower case letters and digits,
// accents folded, other runs of characters one hyphen, at most 50.
export function slugOf(title: string): string {
  const from = "àáâãäåèéêëìíîïòóôõöùúûüýÿñç";
  const to = "aaaaaaeeeeiiiiooooouuuuyync";
  let out = "";
  let dash = false;
  for (const ch of title.toLowerCase()) {
    if (/[a-z0-9]/.test(ch)) {
      out += ch;
      dash = false;
    } else if (/\p{L}/u.test(ch)) {
      const i = from.indexOf(ch);
      out += i >= 0 ? to[i] : "x";
      dash = false;
    } else if (!dash && out.length > 0) {
      out += "-";
      dash = true;
    }
  }
  out = out.replace(/^-+|-+$/g, "");
  if (out.length > 50) out = out.slice(0, 50).replace(/-+$/, "");
  return out;
}

// checkTitle turns a connector check's name into a sentence a person reads.
export function checkTitle(name: string, ok: boolean): string {
  const known: Record<string, [string, string]> = {
    configure: ["The settings are complete", "The settings are not usable"],
    reach: ["Reached the system", "Could not reach the system"],
    credentials: ["Signed in", "Could not sign in"],
    auth: ["Signed in", "Could not sign in"],
    secret: ["The secret is readable", "The secret is missing"],
  };
  const k = known[name.toLowerCase()];
  if (k) return ok ? k[0] : k[1];
  if (/^reach\b/i.test(name)) return ok ? `Reached ${name.slice(6)}` : `Could not reach ${name.slice(6)}`;
  if (/^event\b/i.test(name)) return ok ? `Can read ${name.slice(6)}` : `Cannot read ${name.slice(6)}`;
  if (/^operation\b/i.test(name)) return ok ? `Can ${name.slice(10)}` : `Cannot ${name.slice(10)}`;
  const s = name.replace(/[-_.]/g, " ");
  return s.charAt(0).toUpperCase() + s.slice(1);
}

// flowTitle says a recipe in words when it has no description.
export function flowTitle(r: { name: string; description?: string }): string {
  if (r.description) return r.description.replace(/\.$/, "");
  const s = r.name.replace(/-/g, " ");
  return s.charAt(0).toUpperCase() + s.slice(1);
}
