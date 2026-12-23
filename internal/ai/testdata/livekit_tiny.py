"""Writes livekit_tiny.onnx, a network with the interface of LiveKit WakeWord 2's and none of its sense.

level = level/2 + the mean of the chunk, and step counts the steps; the score is level, or 0 in the first 25
steps, the silence a stream starts from.
"""
import os

import onnx
from onnx import TensorProto as T, helper as h

nodes = [
    h.make_node("ReduceMean", ["chunk"], ["mean"], axes=[1], keepdims=1),
    h.make_node("Mul", ["level", "half"], ["old"]),
    h.make_node("Add", ["old", "mean"], ["level_out"]),
    h.make_node("Add", ["step", "one"], ["step_out"]),
    h.make_node("Less", ["step", "warm"], ["cold"]),
    h.make_node("Reshape", ["level_out", "flat"], ["heard"]),
    h.make_node("Where", ["cold", "zero", "heard"], ["score"]),
]
graph = h.make_graph(
    nodes, "tiny",
    [h.make_tensor_value_info("chunk", T.FLOAT, [1, 1280]), h.make_tensor_value_info("level", T.FLOAT, [1, 1]), h.make_tensor_value_info("step", T.INT64, [1])],
    [h.make_tensor_value_info("score", T.FLOAT, [1]), h.make_tensor_value_info("level_out", T.FLOAT, [1, 1]), h.make_tensor_value_info("step_out", T.INT64, [1])],
    [h.make_tensor("half", T.FLOAT, [], [0.5]), h.make_tensor("zero", T.FLOAT, [1], [0]), h.make_tensor("one", T.INT64, [1], [1]),
     h.make_tensor("warm", T.INT64, [1], [25]), h.make_tensor("flat", T.INT64, [1], [1])])
model = h.make_model(graph, opset_imports=[h.make_opsetid("", 17)], ir_version=8)
onnx.checker.check_model(model)
onnx.save(model, os.path.join(os.path.dirname(os.path.abspath(__file__)), "livekit_tiny.onnx"))
