def test_environment_ready():
    import pydantic
    import yaml

    assert pydantic.__version__ is not None
    assert yaml.__name__ == "yaml"
