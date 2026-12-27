#include <lmdb.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static const char *ID_DB = "rasgueadb_defaultDb__Event__id";

static void usage(const char *argv0) {
    fprintf(stderr,
            "usage: %s TARGET_ENV SOURCE_ENV --deleted=FILE --added=FILE [--mapsize=BYTES]\n",
            argv0);
}

static void die(const char *what, int rc) {
    fprintf(stderr, "%s: %s\n", what, mdb_strerror(rc));
    exit(1);
}

static void die_msg(const char *msg) {
    fprintf(stderr, "%s\n", msg);
    exit(1);
}

static int key_cmp(const MDB_val *a, const MDB_val *b) {
    if (a->mv_size < 8 || b->mv_size < 8) die_msg("Event__id key too short");
    size_t alen = a->mv_size - 8;
    size_t blen = b->mv_size - 8;
    size_t n = alen < blen ? alen : blen;
    int c = memcmp(a->mv_data, b->mv_data, n);
    if (c) return c;
    if (alen < blen) return -1;
    if (alen > blen) return 1;
    uint64_t av, bv;
    memcpy(&av, (const char *)a->mv_data + alen, 8);
    memcpy(&bv, (const char *)b->mv_data + blen, 8);
    if (av < bv) return -1;
    if (av > bv) return 1;
    return 0;
}

static uint64_t levid(const MDB_val *v) {
    if (v->mv_size != 8) die_msg("Event__id value is not u64");
    uint64_t out;
    memcpy(&out, v->mv_data, 8);
    return out;
}

static void write_deleted(FILE *f, const MDB_val *k) {
    static const char hex[] = "0123456789abcdef";
    if (k->mv_size < 40) die_msg("Event__id key too short for id");
    const unsigned char *id = (const unsigned char *)k->mv_data;
    for (int i = 0; i < 32; i++) {
        fputc(hex[id[i] >> 4], f);
        fputc(hex[id[i] & 0x0f], f);
    }
    fputc('\n', f);
}

int main(int argc, char **argv) {
    if (argc < 5) {
        usage(argv[0]);
        return 2;
    }

    const char *targetPath = argv[1];
    const char *sourcePath = argv[2];
    const char *deletedPath = NULL;
    const char *addedPath = NULL;
    size_t mapSize = (size_t)10995116277760ULL;

    for (int i = 3; i < argc; i++) {
        if (strncmp(argv[i], "--deleted=", 10) == 0) {
            deletedPath = argv[i] + 10;
        } else if (strncmp(argv[i], "--added=", 8) == 0) {
            addedPath = argv[i] + 8;
        } else if (strncmp(argv[i], "--mapsize=", 10) == 0) {
            mapSize = (size_t)strtoull(argv[i] + 10, NULL, 10);
        } else {
            usage(argv[0]);
            return 2;
        }
    }
    if (!deletedPath || !addedPath) {
        usage(argv[0]);
        return 2;
    }

    FILE *delOut = fopen(deletedPath, "w");
    if (!delOut) { perror(deletedPath); return 1; }
    FILE *addOut = fopen(addedPath, "w");
    if (!addOut) { perror(addedPath); fclose(delOut); return 1; }

    MDB_env *targetEnv = NULL, *sourceEnv = NULL;
    MDB_txn *targetTxn = NULL, *sourceTxn = NULL;
    MDB_cursor *targetCur = NULL, *sourceCur = NULL;
    int rc;

    if ((rc = mdb_env_create(&targetEnv))) die("env_create target", rc);
    if ((rc = mdb_env_set_maxdbs(targetEnv, 64))) die("set_maxdbs target", rc);
    if ((rc = mdb_env_set_mapsize(targetEnv, mapSize))) die("set_mapsize target", rc);
    if ((rc = mdb_env_open(targetEnv, targetPath, MDB_RDONLY | MDB_NOTLS, 0664))) die("env_open target", rc);

    if ((rc = mdb_env_create(&sourceEnv))) die("env_create source", rc);
    if ((rc = mdb_env_set_maxdbs(sourceEnv, 64))) die("set_maxdbs source", rc);
    if ((rc = mdb_env_set_mapsize(sourceEnv, mapSize))) die("set_mapsize source", rc);
    if ((rc = mdb_env_open(sourceEnv, sourcePath, MDB_RDONLY | MDB_NOTLS, 0664))) die("env_open source", rc);

    if ((rc = mdb_txn_begin(targetEnv, NULL, MDB_RDONLY, &targetTxn))) die("txn_begin target", rc);
    if ((rc = mdb_txn_begin(sourceEnv, NULL, MDB_RDONLY, &sourceTxn))) die("txn_begin source", rc);

    MDB_dbi targetDbi, sourceDbi;
    if ((rc = mdb_dbi_open(targetTxn, ID_DB, 0, &targetDbi))) die("dbi_open target Event__id", rc);
    if ((rc = mdb_dbi_open(sourceTxn, ID_DB, 0, &sourceDbi))) die("dbi_open source Event__id", rc);

    if ((rc = mdb_cursor_open(targetTxn, targetDbi, &targetCur))) die("cursor_open target", rc);
    if ((rc = mdb_cursor_open(sourceTxn, sourceDbi, &sourceCur))) die("cursor_open source", rc);

    MDB_val tk = {0}, tv = {0}, sk = {0}, sv = {0};
    int tret = mdb_cursor_get(targetCur, &tk, &tv, MDB_FIRST);
    int sret = mdb_cursor_get(sourceCur, &sk, &sv, MDB_FIRST);

    uint64_t targetCount = 0, sourceCount = 0, deleted = 0, added = 0;

    while (tret == 0 || sret == 0) {
        if (tret != 0 && tret != MDB_NOTFOUND) die("cursor_get target", tret);
        if (sret != 0 && sret != MDB_NOTFOUND) die("cursor_get source", sret);

        if (tret == 0 && sret == 0) {
            int c = key_cmp(&tk, &sk);
            if (c == 0) {
                targetCount++;
                sourceCount++;
                tret = mdb_cursor_get(targetCur, &tk, &tv, MDB_NEXT);
                sret = mdb_cursor_get(sourceCur, &sk, &sv, MDB_NEXT);
            } else if (c < 0) {
                targetCount++;
                write_deleted(delOut, &tk);
                deleted++;
                tret = mdb_cursor_get(targetCur, &tk, &tv, MDB_NEXT);
            } else {
                sourceCount++;
                fprintf(addOut, "%llu\n", (unsigned long long)levid(&sv));
                added++;
                sret = mdb_cursor_get(sourceCur, &sk, &sv, MDB_NEXT);
            }
        } else if (tret == 0) {
            targetCount++;
            write_deleted(delOut, &tk);
            deleted++;
            tret = mdb_cursor_get(targetCur, &tk, &tv, MDB_NEXT);
        } else {
            sourceCount++;
            fprintf(addOut, "%llu\n", (unsigned long long)levid(&sv));
            added++;
            sret = mdb_cursor_get(sourceCur, &sk, &sv, MDB_NEXT);
        }
    }

    if (fclose(delOut) != 0) { perror(deletedPath); return 1; }
    if (fclose(addOut) != 0) { perror(addedPath); return 1; }

    mdb_cursor_close(targetCur);
    mdb_cursor_close(sourceCur);
    mdb_txn_abort(targetTxn);
    mdb_txn_abort(sourceTxn);
    mdb_env_close(targetEnv);
    mdb_env_close(sourceEnv);

    printf("relay-event-diff target_ids=%llu source_ids=%llu target_only=%llu source_only=%llu\n",
           (unsigned long long)targetCount, (unsigned long long)sourceCount,
           (unsigned long long)deleted, (unsigned long long)added);
    return 0;
}
