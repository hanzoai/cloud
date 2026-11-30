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
try:
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
    from cryptography.hazmat.primitives import serialization
    HAS_CRYPTO = True
except ImportError:
    HAS_CRYPTO = False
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
        pub_raw = base64.b64decode(att["arkhe"]["pubkey_b64"])
        sig = base64.b64decode(att["arkhe"]["signature_b64"])
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
        pub = Ed25519PublicKey.from_public_bytes(pub_raw)
        try:
            pub.verify(sig, bytes.fromhex(digest_old))
            print("FIRMA OK: " + att["arkhe"]["did"])
            print("SELLO: " + att["arkhe"]["seal"])
        except Exception:
            print("RECHAZADO: firma no coincide, sustitución detectada")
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
    trace = {
        "seal": seal,
        "did": did,
        "pubkey_b64": base64.b64encode(pub_raw).decode(),
        "signature_b64": base64.b64encode(sig).decode(),
        "prompts": [args.prompt] if args.prompt else [],
        "decisiones_humanas": [args.decision] if args.decision else [],
        "created_on": utc_now(),
        "offline": True,
        "sync_status": "pending_rekor",
        "nota_legal": "Indicio técnico offline. No es constancia NOM-151. Requiere anclaje posterior."
    }
    attestation = {
        "_type": "https://in-toto.io/Statement/v1",
        "subject": [{"name": art.name, "digest": {"sha256": digest}}],
        "predicateType": "https://slsa.dev/provenance/v1",
        "predicate": {
            "buildDefinition": {"buildType": "arkhe-zero-offline/v1", "externalParameters": {"artifact": art.name, "offline": True}, "resolvedDependencies": []},
            "runDetails": {"builder": {"id": did}, "metadata": {"invocationId": f"arkhe-{digest[:12]}", "startedOn": utc_now(), "finishedOn": utc_now()}}
        },
        "arkhe": trace
    }
    out = pathlib.Path(str(art) + ".arkhe.json")
    out.write_text(json.dumps(attestation, indent=2, ensure_ascii=False))
    sync = {"queue": [attestation], "next_step": "Al reconectar: verificar offline, luego anclar digest en Rekor / Cosign, guardar respuesta en sync_receipt.json"}
    pathlib.Path("sync_bundle.json").write_text(json.dumps(sync, indent=2, ensure_ascii=False))
    print(f"DID: {did}")
    print(f"SHA-256: {digest}")
    print(f"SELLO: {seal}")
    print(f"Guardado: {out} + sync_bundle.json")
if __name__ == "__main__":
    main()
