---------------- MODULE Check ----------------
EXTENDS harness
Spec == init /\ [][step]_s /\ WF_s(step)
===============================================
