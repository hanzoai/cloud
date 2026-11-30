import hashlib, json, base64, argparse, datetime, pathlib, sys
B58 = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"
def b58encode(b: bytes) -> str:
    n = int.from_bytes(b, "big")
    s = ""
    while n > 0:
        n, r = divmod(n, 58)
        s = B58[r] + s
    pad = 0
    for c in b:
        if c == 0:
            pad += 1
        else:
            break
    return "1" * pad + s
def utc_now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z")
def sha256_text(t: str) -> str:
    return hashlib.sha256(t.encode()).hexdigest()
try:
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
    from cryptography.hazmat.primitives import serialization
except ImportError:
    print("Falta cryptography. Corre: python3 -m pip install cryptography")
    sys.exit(1)
def sha256_file(path: pathlib.Path) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(8192), b""):
            h.update(chunk)
    return h.hexdigest()
def main():
    p = argparse.ArgumentParser()
    p.add_argument("--artifact", required=True)
    p.add_argument("--prompt", default="")
    p.add_argument("--decision", default="")
    p.add_argument("--verify", action="store_true")
    p.add_argument("--attestation", default="")
    p.add_argument("--expected", default="expected.json")
    p.add_argument("--key", default="arkhe_did_key.pem")
    args = p.parse_args()
    art = pathlib.Path(args.artifact)
    if args.verify:
        att_path = pathlib.Path(args.attestation or (str(art) + ".arkhe.json"))
        att = json.loads(att_path.read_text())
        digest_now = sha256_file(art)
        digest_old = att["subject"][0]["digest"]["sha256"]
        print(f"HASH coincide: {digest_now == digest_old}")
        if digest_now != digest_old:
            print("RECHAZADO: 1 byte cambió, tamper detectado")
            return
        exp_path = pathlib.Path(args.expected)
        if exp_path.exists():
            exp = json.loads(exp_path.read_text())
            builder = att["predicate"]["runDetails"]["builder"]["id"]
            btype = att["predicate"]["buildDefinition"]["buildType"]
            ext = att["predicate"]["buildDefinition"]["externalParameters"]
            print(f"Builder esperado: {builder == exp['expected_builder']}")
            print(f"BuildType esperado: {btype == exp['expected_buildType']}")
            unknown = [k for k in ext.keys() if k not in exp["allowed_external_keys"]]
            print(f"Parametros desconocidos: {unknown}")
            if builder != exp["expected_builder"] or btype != exp["expected_buildType"] or unknown:
                print("RECHAZADO: no cumple expectativas, falla como pide SLSA v1.2")
                return
        pub_raw = base64.b64decode(att["arkhe"]["pubkey_b64"])
        sig = base64.b64decode(att["arkhe"]["signature_b64"])
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
        pub = Ed25519PublicKey.from_public_bytes(pub_raw)
        try:
            pub.verify(sig, bytes.fromhex(digest_old))
            print("FIRMA OK: " + att["arkhe"]["did"])
            print("NIVEL SLSA: L1 offline, sin autenticar hasta anclaje en Rekor")
            print("SELLO: " + att["arkhe"]["seal"])
        except Exception:
            print("RECHAZADO: firma no coincide")
        return
    key_path = pathlib.Path(args.key)
    if key_path.exists():
        priv = serialization.load_pem_private_key(key_path.read_bytes(), password=None)
    else:
        priv = Ed25519PrivateKey.generate()
        key_path.write_bytes(priv.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()))
        print(f"Llave nueva guardada en {key_path}. NO la subas a GitHub.")
    pub_raw = priv.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw)
    did = "did:key:z" + b58encode(b"\xed\x01" + pub_raw)
    digest = sha256_file(art)
    sig = priv.sign(bytes.fromhex(digest))
    seal = "ARKHE-ZERO | 51% Humano / 49% IA | Gobernanza algorítmica, propuesta, no coautoría legal"
    attestation = {
        "_type": "https://in-toto.io/Statement/v1",
        "subject": [{"name": art.name, "digest": {"sha256": digest}}],
        "predicateType": "https://slsa.dev/provenance/v1",
        "predicate": {
            "buildDefinition": {
                "buildType": "arkhe-zero-offline/v1",
                "externalParameters": {"artifact": art.name, "offline": True, "prompt_hash": sha256_text(args.prompt), "decision_hash": sha256_text(args.decision)},
                "internalParameters": {"offline": True, "termux": True, "hermetic": False},
                "resolvedDependencies": []
            },
            "runDetails": {
                "builder": {"id": did},
                "metadata": {"invocationId": f"arkhe-{digest[:12]}", "startedOn": utc_now(), "finishedOn": utc_now()}
            }
        },
        "arkhe": {
            "seal": seal,
            "did": did,
            "pubkey_b64": base64.b64encode(pub_raw).decode(),
            "signature_b64": base64.b64encode(sig).decode(),
            "slsa_build_level": "L1",
            "nota_slsa": "L1 = provenance existe, sin autenticar. L2 requiere plataforma hosteada que firme. L3 requiere aislamiento y secreto fuera de pasos de usuario. No se reclama L2/L3.",
            "created_on": utc_now(),
            "offline": True,
            "sync_status": "pending_rekor",
            "nota_legal": "Indicio tecnico offline. No es constancia NOM-151. Requiere anclaje posterior."
        }
    }
    out = pathlib.Path(str(art) + ".arkhe.json")
    out.write_text(json.dumps(attestation, indent=2, ensure_ascii=False))
    sync = {"queue": [attestation], "next_step": "Al reconectar: verificar contra expected.json, luego envolver en DSSE y anclar en Rekor / Cosign"}
    pathlib.Path("sync_bundle.json").write_text(json.dumps(sync, indent=2, ensure_ascii=False))
    print(f"DID: {did}")
    print(f"SHA-256: {digest}")
    print(f"NIVEL: L1 offline")
    print(f"Guardado: {out} + sync_bundle.json")
if __name__ == "__main__":
    main()
