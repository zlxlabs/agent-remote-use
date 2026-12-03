<!-- The PR description is machine-read by automated review: the five section
     headings below are parsed, and the quality of the review you get depends
     directly on what you write here. Complete every section in English. State
     the goal, the behavioral contract, the blast radius, how you verified the
     change, and how to revert it. -->

## 目标

<!-- What problem does this PR solve, and who is it for? Link issues with #N. -->

## 行为契约

<!-- Invariants that hold after merge, each one independently checkable;
     review findings should trace back to these items. -->

## 威胁模型 / 影响面

<!-- The automated reviewer has no repository checkout; it only sees the diff
     and this section. Describe:
     - who calls the changed code (consumers of this function/script/artifact)
     - who produces and who consumes the data or files being read/written
       (producer/consumer)
     - the real deployment shape (single instance or replicas, run as which
       identity, who triggers it)
     - known non-issues (trusted inputs produced by maintainer tooling, paths
       that cannot be reached) and why they are low severity -- if you do not
       state them, the review will keep drilling into these shapes. -->

## 验证

<!-- Commands you ran and their verbatim results; for probabilistic changes,
     state how many times you ran them; changes that cross a release boundary
     (artifact/JSON) need evidence from the real producer (fixture). -->

## 怎么撤回

<!-- How to revert this PR:
     - Ordinary code or config: state whether a plain revert is enough and
       whether redeployment is needed.
     - With DB migrations, data writes/transforms, or external side effects:
       list the reverse migration / compensation steps and their order; if it
       cannot be rolled back safely, describe the recovery path.
     - No migration or data action: state "plain revert is enough; no
       migration/data rollback". -->
